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
	return BuildPackageResolvedWithDeps(fset, files, info, reg, nil)
}

// BuildPackageResolvedWithDeps lowers every function, method, and nested
// closure with a body across files, incorporating generic function requirements
// inferred from imported non-stdlib dependencies (P122).
func BuildPackageResolvedWithDeps(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry, depGenericReqs map[string]*GenericFuncReqs) []*Function {
	if reg == nil {
		reg = schema.NewRegistry()
	}

	genericReqs, genericReqsByKey := analyzePackageGenericReqsWithDeps(fset, files, info, reg, depGenericReqs)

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
			funcs = append(funcs, buildFuncWithClosuresOpts(fset, fd, info, reg, genericReqs, genericReqsByKey, false)...)
		}
	}
	funcs = append(funcs, buildPkgInitFunc(fset, files, info, reg, genericReqs, genericReqsByKey)...)
	return funcs
}

// buildPkgInitFunc synthesizes a CFG function `$pkg_init` lowering all
// package-level `var` initializers (including IIFEs, closures, and global
// ownership moves) so they are borrow-checked just like `init()` (P116).
func buildPkgInitFunc(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry, genericReqs map[*types.Func]*GenericFuncReqs, genericReqsByKey map[string]*GenericFuncReqs) []*Function {
	var initSpecs []*ast.ValueSpec
	var firstPos token.Pos
	for _, file := range files {
		if file == nil {
			continue
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Values) == 0 {
					continue
				}
				if !firstPos.IsValid() {
					firstPos = vs.Pos()
				}
				initSpecs = append(initSpecs, vs)
			}
		}
	}
	if len(initSpecs) == 0 {
		return nil
	}
	fn := NewFunction("$pkg_init", firstPos, fset)
	b := &builder{
		fn:               fn,
		fset:             fset,
		info:             info,
		reg:              reg,
		genericReqs:      genericReqs,
		genericReqsByKey: genericReqsByKey,
		cur:             fn.Entry,
		vars:            make(map[*types.Var]LocalID),
		labels:          make(map[string]BlockID),
		errGuards:       make(map[LocalID][]LocalID),
		methodVals:      make(map[LocalID][]boundMethodVal),
		methodExprs:     make(map[LocalID][]boundMethodExpr),
		closureEffects:  make(map[LocalID]closureEffectSummary),
		scopedParam:     -1,
		scopedAliases:   make(map[LocalID]bool),
		readOnlyAliases: make(map[LocalID]bool),
		lockedMutexes:   make(map[lockKey]BorrowKind),
		lockNames:       make(map[lockKey]string),
		lockLocals:      make(map[lockKey]LocalID),
		mutexAliases:    make(map[lockKey]lockKey),
	}
	for _, vs := range initSpecs {
		targets := make([]*Place, len(vs.Names))
		for i, ident := range vs.Names {
			if ident.Name == "_" {
				continue
			}
			if v, ok := b.info.Defs[ident].(*types.Var); ok {
				id := b.ensureGlobalVar(v, ident.Pos())
				p := LocalPlace(id)
				targets[i] = &p
			}
		}
		if len(vs.Values) == 1 && len(vs.Names) > 1 {
			b.lowerMultiRHS(vs.Values[0], targets, vs.Pos())
			continue
		}
		for i := 0; i < len(vs.Names) && i < len(vs.Values); i++ {
			if targets[i] == nil {
				b.lowerDiscardedExpr(vs.Values[i])
			} else {
				delete(b.errGuards, targets[i].Base)
				b.lowerExprInto(vs.Values[i], targets[i])
			}
		}
	}
	if !b.isTerminated() {
		b.terminate(&TermReturn{})
	}
	res := make([]*Function, 0, 1+len(b.closures))
	res = append(res, fn)
	res = append(res, b.closures...)
	return res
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
	return buildFuncWithClosuresOpts(fset, decl, info, reg, nil, nil, false)
}

func buildFuncWithClosuresOpts(fset *token.FileSet, decl *ast.FuncDecl, info *types.Info, reg *schema.Registry, genericReqs map[*types.Func]*GenericFuncReqs, genericReqsByKey map[string]*GenericFuncReqs, treatTypeParamsOwned bool) []*Function {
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
		genericReqsByKey:     genericReqsByKey,
		treatTypeParamsOwned: treatTypeParamsOwned,
		cur:                  fn.Entry,
		vars:                 make(map[*types.Var]LocalID),
		labels:               make(map[string]BlockID),
		errGuards:            make(map[LocalID][]LocalID),
		methodVals:           make(map[LocalID][]boundMethodVal),
		methodExprs:          make(map[LocalID][]boundMethodExpr),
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
	// P126_b: If the function body contains any `goto`, pre-scan closure and
	// method-value assignments so calls preceding a backward-goto assignment
	// (`goto setup; run: f(); x.Drop(); setup: f = x.Drop; goto run`) still
	// see the assigned effect.
	b.prescanGotoFuncAssigns(decl.Body)
	b.lowerBlockStmt(decl.Body)

	// Ensure the final block is terminated.
	if !b.isTerminated() {
		b.replayDeferredNamedAssigns()
		if len(b.namedResults) > 0 {
			vals := make([]Place, len(b.namedResults))
			for i, id := range b.namedResults {
				vals[i] = LocalPlace(id)
			}
			b.emit(&StmtReturn{Values: vals, Pos: decl.Body.Rbrace})
		}
		b.emitEscapedBorrowReads(decl.Body.Rbrace)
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
				// P106: A pointer `*own.Ref[T]` is a writable slot holding a Ref
				// (`*dst = r` rebinds which Ref is stored without mutating T).
				if pkgPath, typeName, _ := namedTypeInfo(named); isOwnPkgPath(pkgPath) && typeName == "Ref" {
					return KindCopy, false, nil
				}
				return kind, mustDrop, dropMethods
			}
		}
		return KindCopy, false, nil
	}

	// Recursively classify containers and structs containing borrow or owned values.
	// Priority: KindMut > KindOwned > KindRef (P30, P31).
	switch u := t.Underlying().(type) {
	case *types.Slice:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		ek, _, _ := classifyTypeVisited(u.Elem(), reg, visited, treatTypeParamsOwned)
		if ek == KindMut || ek == KindOwned || ek == KindRef {
			return ek, false, nil
		}
	case *types.Array:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		ek, _, _ := classifyTypeVisited(u.Elem(), reg, visited, treatTypeParamsOwned)
		if ek == KindMut || ek == KindOwned || ek == KindRef {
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
		if kk == KindOwned || vk == KindOwned {
			return KindOwned, false, nil
		}
		if kk == KindRef || vk == KindRef {
			return KindRef, false, nil
		}
	case *types.Struct:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		// P68 / ev_p68: Defined types over `own.Own[T]` (`type MyOwn own.Own[[]int]`)
		// and `own.Mut[T]` (`type MyMut own.Mut[int]`) inherit Own's `struct{ val T }`
		// or Mut/Ref/Shared's `struct{ ptr *T }` with an unexported field belonging to
		// the `own` package; preserve non-copyable ownership kinds instead of KindCopy.
		if u.NumFields() == 1 {
			f0 := u.Field(0)
			if f0.Pkg() != nil && isOwnPkgPath(f0.Pkg().Path()) {
				switch f0.Name() {
				case "val":
					return KindOwned, false, nil
				case "ptr":
					return KindMut, false, nil
				}
			}
		}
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
		if foundOwned {
			return KindOwned, false, nil
		}
		if foundRef {
			return KindRef, false, nil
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
	label          string
	breakBB        BlockID
	continueBB     BlockID // -1 when continue is not valid (switch/select)
	bodyLocalStart int     // first LocalID declared in loop body (-1 for switch/select)
}

type boundMethodVal struct {
	recvPlace  Place
	recvType   types.Type
	sel        *types.Selection
	methodName string
	ownType    string // non-empty when receiver is own.Own/Ref/Mut/Shared
}

type boundMethodExpr struct {
	recvType   types.Type
	sel        *types.Selection
	typeName   string
	methodName string
	isOwn      bool
}

type returnedOrigin struct {
	place    Place
	kind     BorrowKind
	isBorrow bool // true if borrowing an owner (y.Borrow()/y.BorrowMut()), false if reborrowing an existing ref/mut
}

type closureEffectSummary struct {
	mustDrops        []Place               // dropped/moved on every exit path
	mayDrops         []Place               // dropped/moved on at least one (but not all) paths
	ownershipIntakes []Place               // places moved into own.New*/Set/Replace (propagates to slice aliases)
	writes           []Place
	reads            []Place
	capturedBorrows  map[string]bool       // place keys already held via capture loans on the closure
	namedAssigns     []deferredNamedAssign // assignments to enclosing named result vars (P101)
	returnedOrigins  []returnedOrigin      // outer borrow/owner origins returned by closure (P124)
	yieldedOrigins   []returnedOrigin      // outer borrow/owner origins passed to yield(...) in range-over-func (P127/P157)
}

type deferredNamedAssign struct {
	target Place
	rhs    ast.Expr
	pos    token.Pos
}

type deferredEffect struct {
	writes []Place
	reads  []Place
	pos    token.Pos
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
	genericReqsByKey     map[string]*GenericFuncReqs
	treatTypeParamsOwned bool
	cur                  BlockID
	vars                 map[*types.Var]LocalID
	labels               map[string]BlockID
	namedResults         []LocalID
	targets              []branchTarget
	fallthroughB         BlockID // target block for `fallthrough` inside a switch case (-1 if none)
	tempIdx              int
	errGuards            map[LocalID][]LocalID // error local -> must-drop resources guarded by err != nil
	methodVals           map[LocalID][]boundMethodVal
	methodExprs          map[LocalID][]boundMethodExpr
	closureEffects       map[LocalID]closureEffectSummary
	fieldClosureEffects  map[string]closureEffectSummary
	fieldMethodVals      map[string]boundMethodVal
	elemClosureEffects   map[LocalID]closureEffectSummary
	elemMethodVals       map[LocalID]boundMethodVal
	activeRangeFuncIters []Place
	preScannedClosures   map[*types.Var]*ast.FuncLit
	preScannedMethodVals map[*types.Var]*ast.SelectorExpr // place key (e.g. "h.fn") -> closure summary stored in struct field
	scopedParam          LocalID                         // >= 0 inside own.With/WithMut/WithMutDo/BorrowField*/WithLock* callbacks (and nested closures)
	ownsScopedParam      bool                            // true only for the closure that directly introduces scopedParam
	returnedScopedRef    bool                            // set if a return stmt in this closure returns a ref derived from scopedParam
	scopedAliases        map[LocalID]bool
	readOnlyAliases      map[LocalID]bool
	readOnlyPlaces       map[string]bool // projected places (e.g. "box.s") storing read-only aliases inside own.With
	inBorrowField        bool
	inCloneCallback      bool            // true inside `own.Clone(r, func(d T) T { ... })` by-value clone callbacks (P109)
	cloneClonedFields    map[string]bool // struct fields on `d` replaced with fresh independent storage (P109)
	inMutexLock          bool            // true inside Mutex/RWMutex WithLock/WithRLock callbacks (and nested WithMut/With)
	lockedMutexes        map[lockKey]BorrowKind
	lockNames            map[lockKey]string
	lockLocals           map[lockKey]LocalID
	mutexAliases         map[lockKey]lockKey
	capturedOuter        map[LocalID]bool
	borrowCarriers       map[LocalID]bool // locals that received borrow origins via StmtBorrow or StmtReborrow (including LoanID: -1)
	escapedBorrows       []LocalID
	deferredEffects      []deferredEffect
	deferredNamedAssigns []deferredNamedAssign
	blockEscaped         map[BlockID][]LocalID
	blockDeferredEffects map[BlockID][]deferredEffect
	blockDeferredNamed   map[BlockID][]deferredNamedAssign
	loweredBlocks        map[BlockID]bool
	closures             []*Function
	closureIdx           int
	branchDepth          int
	inReturn             bool
	inEscaping           bool
	inDeferCall          bool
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
	switch st := s.(type) {
	case *StmtReborrow:
		if b.borrowCarriers == nil {
			b.borrowCarriers = make(map[LocalID]bool)
		}
		b.borrowCarriers[st.Target] = true
	case *StmtBorrow:
		if b.borrowCarriers == nil {
			b.borrowCarriers = make(map[LocalID]bool)
		}
		b.borrowCarriers[st.Target] = true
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
		b.applyDeclaredParamMode(recvSlots[0], spec.Receiver)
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
			b.applyDeclaredParamMode(paramSlots[pIdx], pSpec.Mode)
		}
	}
	for retIdx, retSpec := range spec.Returns {
		if retSpec.Mode == schema.ModeMut {
			if b.fn.DeclaredReturnMut == nil {
				b.fn.DeclaredReturnMut = make(map[int]bool)
			}
			b.fn.DeclaredReturnMut[retIdx] = true
		}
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

func (b *builder) applyDeclaredParamMode(id LocalID, mode schema.Mode) {
	loc := &b.fn.Locals[id]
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
			pkgPath, typeName, _ := namedTypeInfo(loc.Type)
			if !(isOwnPkgPath(pkgPath) && (typeName == "Ref" || typeName == "Shared")) {
				if b.readOnlyAliases == nil {
					b.readOnlyAliases = make(map[LocalID]bool)
				}
				b.readOnlyAliases[id] = true
			}
		}
	case schema.ModeMut:
		loc.Kind = KindMut
		loc.IsContainer = false
	case schema.ModeShared:
		loc.Kind = KindShared
		loc.IsContainer = false
	}
}

func isPkgGlobalVar(v *types.Var) bool {
	return v != nil && v.Pkg() != nil && v.Parent() == v.Pkg().Scope()
}

func (b *builder) ensureGlobalVar(v *types.Var, pos token.Pos) LocalID {
	if id, ok := b.vars[v]; ok {
		return id
	}
	id := b.ensureVar(v, pos, true)
	b.fn.Locals[id].IsGlobal = true
	return id
}

// upgradeLocalKind transitions a local's OwnershipKind to kind while keeping
// IsContainer accurate for container types (`[]any`, `map[K]any`, structs
// holding `any` / `own.Ref`, P161) so storing a Ref does not turn a mutable
// container into a read-only reference handle.
func (b *builder) upgradeLocalKind(id LocalID, kind OwnershipKind) {
	b.fn.Locals[id].Kind = kind
	if kind == KindRef || kind == KindMut {
		if isContainerType(b.fn.Locals[id].Type, b.reg) && !b.readOnlyAliases[id] {
			b.fn.Locals[id].IsContainer = true
		}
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
			b.upgradeLocalKind(target, KindMut)
		} else {
			b.upgradeLocalKind(target, KindRef)
		}
	}
	b.emit(&StmtBorrow{
		LoanID:   loanID,
		Target:   target,
		Borrowed: borrowed,
		Kind:     kind,
		Pos:      pos,
	})
	if b.inDeferCall {
		b.escapedBorrows = append(b.escapedBorrows, target)
	}
	return loanID
}

func (b *builder) addReborrow(target LocalID, source LocalID, kind BorrowKind, pos token.Pos) LoanID {
	return b.addReborrowFieldsMerge(target, source, nil, kind, pos, false)
}

func (b *builder) addReborrowFields(target LocalID, source LocalID, fields []string, kind BorrowKind, pos token.Pos) LoanID {
	return b.addReborrowFieldsMerge(target, source, fields, kind, pos, false)
}

func (b *builder) addReborrowMerge(target LocalID, source LocalID, kind BorrowKind, pos token.Pos, merge bool) LoanID {
	return b.addReborrowFieldsMerge(target, source, nil, kind, pos, merge)
}

func (b *builder) addReborrowFieldsMerge(target LocalID, source LocalID, fields []string, kind BorrowKind, pos token.Pos, merge bool) LoanID {
	if target == source && len(fields) == 0 {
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
	borrowed := LocalPlace(source)
	for _, f := range fields {
		borrowed = borrowed.WithField(f)
	}
	pt := Point{Block: b.cur, StmtIdx: len(b.curBlock().Stmts)}
	loanID := b.fn.AddLoan(Loan{
		Kind:     kind,
		Borrowed: borrowed,
		Target:   target,
		Point:    pt,
		Pos:      pos,
	})
	if b.fn.Locals[target].Kind == KindCopy || (kind == BorrowMut && b.fn.Locals[target].Kind == KindRef) {
		if kind == BorrowMut {
			b.upgradeLocalKind(target, KindMut)
		} else {
			b.upgradeLocalKind(target, KindRef)
		}
	}
	b.emit(&StmtReborrow{
		LoanID: loanID,
		Target: target,
		Source: source,
		Fields: fields,
		Kind:   kind,
		Merge:  merge,
		Pos:    pos,
	})
	if b.inDeferCall {
		b.escapedBorrows = append(b.escapedBorrows, target)
	}
	return loanID
}

// buildClosureFunc lowers an inline *ast.FuncLit as a standalone *Function
// (named "<Outer>$closureN") so borrowck validates its body independently.
func (b *builder) buildClosureFunc(fl *ast.FuncLit) {
	b.buildClosureFuncWithOpts(fl, false, false, false)
}

// buildClosureFuncDetached lowers a closure spawned in a separate goroutine
// (`go func() { ... }()`), so it does NOT inherit the parent goroutine's held
// mutex locks (P82: locking a cloned mutex in a spawned goroutine blocks until
// unlock rather than synchronously deadlocking).
func (b *builder) buildClosureFuncDetached(fl *ast.FuncLit) {
	b.buildClosureFuncFull(fl, false, false, false, lockKey{}, "", false, BorrowShared, true)
}

func (b *builder) buildClosureFuncWithOpts(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField bool) bool {
	return b.buildClosureFuncWithLock(fl, readOnlyFirstParam, scopedFirstParam, inBorrowField, lockKey{}, "", false, BorrowShared)
}

func (b *builder) buildCloneCallback(fl *ast.FuncLit) bool {
	return b.buildClosureFuncCore(fl, true, true, false, true, lockKey{}, "", false, BorrowShared, false)
}

func (b *builder) buildClosureFuncWithLock(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField bool, lockK lockKey, lockDisplay string, hasLock bool, lockKind BorrowKind) bool {
	return b.buildClosureFuncCore(fl, readOnlyFirstParam, scopedFirstParam, inBorrowField, false, lockK, lockDisplay, hasLock, lockKind, false)
}

func (b *builder) buildClosureFuncFull(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField bool, lockK lockKey, lockDisplay string, hasLock bool, lockKind BorrowKind, detached bool) bool {
	return b.buildClosureFuncCore(fl, readOnlyFirstParam, scopedFirstParam, inBorrowField, false, lockK, lockDisplay, hasLock, lockKind, detached)
}

func (b *builder) buildClosureFuncCore(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField, inCloneCallback bool, lockK lockKey, lockDisplay string, hasLock bool, lockKind BorrowKind, detached bool) bool {
	return b.buildClosureFuncCoreWithArgs(fl, readOnlyFirstParam, scopedFirstParam, inBorrowField, inCloneCallback, lockK, lockDisplay, hasLock, lockKind, detached, nil, nil)
}

func (b *builder) buildClosureFuncWithCallArgs(fl *ast.FuncLit, callArgs []ast.Expr) {
	var extraScoped, extraReadOnly []int
	for i, arg := range callArgs {
		if b.scopedParam >= 0 && b.exprCarriesScopedRef(arg) {
			extraScoped = append(extraScoped, i)
		}
		if (len(b.readOnlyAliases) > 0 || len(b.readOnlyPlaces) > 0) && b.exprCarriesReadOnlyRef(arg) {
			extraReadOnly = append(extraReadOnly, i)
		}
	}
	b.buildClosureFuncCoreWithArgs(fl, false, false, false, false, lockKey{}, "", false, BorrowShared, false, extraScoped, extraReadOnly)
}

func (b *builder) buildClosureFuncCoreWithArgs(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField, inCloneCallback bool, lockK lockKey, lockDisplay string, hasLock bool, lockKind BorrowKind, detached bool, extraScopedParams, extraReadOnlyParams []int) bool {
	if fl == nil || fl.Body == nil {
		return false
	}
	b.closureIdx++
	cname := fmt.Sprintf("%s$closure%d", b.fn.Name, b.closureIdx)
	cfn := NewFunction(cname, fl.Pos(), b.fset)
	locked := make(map[lockKey]BorrowKind, len(b.lockedMutexes)+1)
	lockNames := make(map[lockKey]string, len(b.lockNames)+1)
	if !detached {
		for k, v := range b.lockedMutexes {
			locked[k] = v
		}
		for k, v := range b.lockNames {
			lockNames[k] = v
		}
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
		genericReqsByKey:     b.genericReqsByKey,
		treatTypeParamsOwned: b.treatTypeParamsOwned,
		cur:                  cfn.Entry,
		vars:                 make(map[*types.Var]LocalID),
		labels:               make(map[string]BlockID),
		errGuards:            make(map[LocalID][]LocalID),
		methodVals:           make(map[LocalID][]boundMethodVal),
		methodExprs:          make(map[LocalID][]boundMethodExpr),
		closureEffects:       make(map[LocalID]closureEffectSummary),
		scopedParam:          -1,
		ownsScopedParam:      scopedFirstParam,
		scopedAliases:        make(map[LocalID]bool),
		readOnlyAliases:      make(map[LocalID]bool),
		inBorrowField:        inBorrowField,
		inCloneCallback:      inCloneCallback,
		cloneClonedFields:    make(map[string]bool),
		inMutexLock:          !detached && (b.inMutexLock || hasLock),
		lockedMutexes:        locked,
		lockNames:            lockNames,
		lockLocals:           make(map[lockKey]LocalID),
		mutexAliases:         aliases,
		capturedOuter:        make(map[LocalID]bool),
	}

	if readOnlyFirstParam || scopedFirstParam || inBorrowField || inCloneCallback {
		cfn.IsSingleCallClosure = true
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
		// P109: For `own.Clone(r, func(d Struct) Struct)` by-value struct copies,
		// allow replacing struct fields on the local stack copy (`d.Tags = fresh`)
		// while marking each ref-bearing field read-only until replaced.
		cb.fn.Locals[paramIDs[0]].Kind = KindRef
		cb.readOnlyAliases[paramIDs[0]] = true
		if inCloneCallback && cb.fn.Locals[paramIDs[0]].Type != nil {
			if st, ok := types.Unalias(cb.fn.Locals[paramIDs[0]].Type).Underlying().(*types.Struct); ok {
				cb.fn.Locals[paramIDs[0]].IsContainer = true
				if cb.readOnlyPlaces == nil {
					cb.readOnlyPlaces = make(map[string]bool)
				}
				for i := 0; i < st.NumFields(); i++ {
					f := st.Field(i)
					if ContainsRefType(f.Type()) {
						cb.readOnlyPlaces[LocalPlace(paramIDs[0]).WithField(f.Name()).Key()] = true
					}
				}
			}
		}
	}
	if scopedFirstParam && len(paramIDs) > 0 {
		cb.scopedParam = paramIDs[0]
		cb.scopedAliases[paramIDs[0]] = true
	}
	// P129: Propagate scoped/read-only taint to parameters of immediately
	// invoked or deferred closures (`defer func(x Mut[int]) { escaped = x }(g)`
	// or `defer func(s []int) { s[0] = 77 }(*p)`).
	for _, idx := range extraScopedParams {
		if idx >= 0 && idx < len(paramIDs) && paramIDs[idx] >= 0 {
			cb.scopedAliases[paramIDs[idx]] = true
			if cb.scopedParam < 0 {
				cb.scopedParam = paramIDs[idx]
			}
		}
	}
	for _, idx := range extraReadOnlyParams {
		if idx >= 0 && idx < len(paramIDs) && paramIDs[idx] >= 0 {
			cb.readOnlyAliases[paramIDs[idx]] = true
			cb.fn.Locals[paramIDs[idx]].Kind = KindRef
			cb.fn.Locals[paramIDs[idx]].IsContainer = false
		}
	}

	// Register captured outer variables as parameters so they start initialized
	// and are not treated as closure-owned MustDrop leaks.
	outerToInner := make(map[LocalID]LocalID)
	innerToOuter := make(map[LocalID]LocalID)
	ensureOuterCaptured := func(outerID LocalID, pos token.Pos) (LocalID, bool) {
		if innerID, ok := outerToInner[outerID]; ok {
			return innerID, true
		}
		v := b.varOfLocal(outerID)
		if v == nil {
			return -1, false
		}
		id := cb.ensureVar(v, pos, true)
		outerToInner[outerID] = id
		innerToOuter[id] = outerID
		if b.fn.Locals[outerID].IsGlobal {
			cb.fn.Locals[id].IsGlobal = true
		} else {
			cb.fn.Locals[id].IsCapturedOuter = true
		}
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
		return id, true
	}
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if outerID, existsInOuter := b.vars[v]; existsInOuter {
				ensureOuterCaptured(outerID, ident.Pos())
			}
		}
		return true
	})

	// P123: Propagate enclosing closureEffects, methodVals, and methodExprs into
	// nested closures so calling an outer closure/method-value/method-expr inside
	// a nested closure (e.g. `func() { r := x.Borrow(); setX(99); r.Deref() }()`)
	// enforces its read/write/drop effects against the nested closure's loans!
	remapOuterPlace := func(p Place) (Place, bool) {
		innerBase, ok := ensureOuterCaptured(p.Base, fl.Pos())
		if !ok {
			return Place{}, false
		}
		return Place{Base: innerBase, Projections: append([]Projection(nil), p.Projections...)}, true
	}
	remapOuterPlaces := func(ps []Place) []Place {
		var out []Place
		for _, p := range ps {
			if rp, ok := remapOuterPlace(p); ok {
				out = append(out, rp)
			}
		}
		return out
	}
	initialOuterIDs := make([]LocalID, 0, len(outerToInner))
	for oid := range outerToInner {
		initialOuterIDs = append(initialOuterIDs, oid)
	}
	for _, oid := range initialOuterIDs {
		innerID := outerToInner[oid]
		if ce, hasCE := b.closureEffects[oid]; hasCE {
			remapped := closureEffectSummary{
				mustDrops:        remapOuterPlaces(ce.mustDrops),
				mayDrops:         remapOuterPlaces(ce.mayDrops),
				ownershipIntakes: remapOuterPlaces(ce.ownershipIntakes),
				writes:           remapOuterPlaces(ce.writes),
				reads:            remapOuterPlaces(ce.reads),
			}
			cb.closureEffects[innerID] = remapped
		}
		if mvs, hasMV := b.methodVals[oid]; hasMV {
			var remappedMVs []boundMethodVal
			for _, mv := range mvs {
				if rp, ok := remapOuterPlace(mv.recvPlace); ok {
					mvCopy := mv
					mvCopy.recvPlace = rp
					remappedMVs = append(remappedMVs, mvCopy)
				}
			}
			if len(remappedMVs) > 0 {
				cb.methodVals[innerID] = remappedMVs
			}
		}
		if mes, hasME := b.methodExprs[oid]; hasME {
			cb.methodExprs[innerID] = append([]boundMethodExpr(nil), mes...)
		}
	}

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

	// P123_b: Propagate scoped/read-only taint assigned to an outer local inside
	// an inner closure (e.g. `var tmp own.Mut[int]; func() { tmp = g }()`) back
	// to the enclosing scoped callback builder.
	if b.scopedParam >= 0 && !scopedFirstParam {
		for innerID := range cb.scopedAliases {
			if oid, ok := innerToOuter[innerID]; ok && oid != b.scopedParam {
				if b.scopedAliases == nil {
					b.scopedAliases = make(map[LocalID]bool)
				}
				b.scopedAliases[oid] = true
			}
		}
	}
	if (len(b.readOnlyAliases) > 0 || len(b.readOnlyPlaces) > 0) && !readOnlyFirstParam {
		for innerID := range cb.readOnlyAliases {
			if oid, ok := innerToOuter[innerID]; ok && oid != b.scopedParam {
				if b.readOnlyAliases == nil {
					b.readOnlyAliases = make(map[LocalID]bool)
				}
				b.readOnlyAliases[oid] = true
			}
		}
	}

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
	// P141: Replay deferred closure effects in reverse (LIFO) order so later
	// defers run before earlier defers (catching mutate-before-read conflicts
	// while allowing valid read-before-mutate LIFO ordering).
	for i := len(b.deferredEffects) - 1; i >= 0; i-- {
		de := b.deferredEffects[i]
		p := de.pos
		if !p.IsValid() {
			p = pos
		}
		for _, wp := range de.writes {
			b.emit(&StmtWrite{Place: wp, Pos: p})
		}
		for _, rp := range de.reads {
			b.emit(&StmtRead{Place: rp, Pos: p})
		}
	}
	for _, id := range b.escapedBorrows {
		b.emit(&StmtRead{Place: LocalPlace(id), Pos: pos})
	}
}

func (b *builder) replayDeferredNamedAssigns() {
	for _, dna := range b.deferredNamedAssigns {
		if len(dna.target.Projections) == 0 {
			tp := dna.target
			b.lowerExprInto(dna.rhs, &tp)
		} else {
			if tmpPlace, hasTmp := b.resolveOrMaterializePlace(dna.rhs); hasTmp {
				b.assignTempToProjectedLHS(dna.target, tmpPlace, dna.pos)
			} else {
				b.lowerExpr(dna.rhs)
			}
		}
	}
}

func (b *builder) isEscapedBorrow(id LocalID) bool {
	for _, eid := range b.escapedBorrows {
		if eid == id {
			return true
		}
	}
	for _, de := range b.deferredEffects {
		for _, rp := range de.reads {
			if rp.Base == id {
				return true
			}
		}
		for _, wp := range de.writes {
			if wp.Base == id {
				return true
			}
		}
	}
	return false
}

func mergeDeferredEffects(base, extra []deferredEffect) []deferredEffect {
	if len(extra) == 0 {
		return append([]deferredEffect(nil), base...)
	}
	if len(base) == 0 {
		return append([]deferredEffect(nil), extra...)
	}
	out := append([]deferredEffect(nil), base...)
	seen := make(map[token.Pos]bool, len(base))
	for _, de := range base {
		seen[de.pos] = true
	}
	for _, de := range extra {
		if !seen[de.pos] {
			seen[de.pos] = true
			out = append(out, de)
		}
	}
	return out
}

func mergeDeferredNamedAssigns(base, extra []deferredNamedAssign) []deferredNamedAssign {
	if len(extra) == 0 {
		return append([]deferredNamedAssign(nil), base...)
	}
	if len(base) == 0 {
		return append([]deferredNamedAssign(nil), extra...)
	}
	out := append([]deferredNamedAssign(nil), base...)
	type dnaKey struct {
		target string
		pos    token.Pos
	}
	seen := make(map[dnaKey]bool, len(base))
	for _, d := range base {
		seen[dnaKey{d.target.Key(), d.pos}] = true
	}
	for _, d := range extra {
		k := dnaKey{d.target.Key(), d.pos}
		if !seen[k] {
			seen[k] = true
			out = append(out, d)
		}
	}
	return out
}

func (b *builder) recordDeferredToBlock(targetBB BlockID) {
	if len(b.escapedBorrows) > 0 {
		if b.blockEscaped == nil {
			b.blockEscaped = make(map[BlockID][]LocalID)
		}
		b.blockEscaped[targetBB] = mergeEscapedBorrows(b.blockEscaped[targetBB], b.escapedBorrows)
	}
	if len(b.deferredEffects) > 0 {
		if b.blockDeferredEffects == nil {
			b.blockDeferredEffects = make(map[BlockID][]deferredEffect)
		}
		b.blockDeferredEffects[targetBB] = mergeDeferredEffects(b.blockDeferredEffects[targetBB], b.deferredEffects)
	}
	if len(b.deferredNamedAssigns) > 0 {
		if b.blockDeferredNamed == nil {
			b.blockDeferredNamed = make(map[BlockID][]deferredNamedAssign)
		}
		b.blockDeferredNamed[targetBB] = mergeDeferredNamedAssigns(b.blockDeferredNamed[targetBB], b.deferredNamedAssigns)
	}
}

func (b *builder) mergeDeferredFromBlock(bb BlockID) {
	if esc := b.blockEscaped[bb]; len(esc) > 0 {
		b.escapedBorrows = mergeEscapedBorrows(b.escapedBorrows, esc)
	}
	if eff := b.blockDeferredEffects[bb]; len(eff) > 0 {
		b.deferredEffects = mergeDeferredEffects(b.deferredEffects, eff)
	}
	if dna := b.blockDeferredNamed[bb]; len(dna) > 0 {
		b.deferredNamedAssigns = mergeDeferredNamedAssigns(b.deferredNamedAssigns, dna)
	}
}

// spliceBackwardGotoDefers handles a backward `goto label` when defers were
// registered before the jump (P140: GotoBeforeDeferBorrow / GotoBeforeDeferNamedReturn):
// replays deferred named return assignments before the jump and splices deferred
// borrow reads/effects into all return blocks reachable from labelBB.
func (b *builder) spliceBackwardGotoDefers(labelBB BlockID, pos token.Pos) {
	if len(b.deferredNamedAssigns) > 0 {
		b.replayDeferredNamedAssigns()
	}
	if len(b.escapedBorrows) == 0 && len(b.deferredEffects) == 0 {
		return
	}
	visited := make(map[BlockID]bool)
	queue := []BlockID{labelBB}
	visited[labelBB] = true
	for len(queue) > 0 {
		bid := queue[0]
		queue = queue[1:]
		if int(bid) < 0 || int(bid) >= len(b.fn.Blocks) {
			continue
		}
		bb := b.fn.Blocks[bid]
		if bb.Term == nil {
			continue
		}
		switch bb.Term.(type) {
		case *TermReturn, *TermUnreachable:
			for i := len(b.deferredEffects) - 1; i >= 0; i-- {
				de := b.deferredEffects[i]
				p := de.pos
				if !p.IsValid() {
					p = pos
				}
				for _, wp := range de.writes {
					bb.Stmts = append(bb.Stmts, &StmtWrite{Place: wp, Pos: p})
				}
				for _, rp := range de.reads {
					bb.Stmts = append(bb.Stmts, &StmtRead{Place: rp, Pos: p})
				}
			}
			for _, id := range b.escapedBorrows {
				bb.Stmts = append(bb.Stmts, &StmtRead{Place: LocalPlace(id), Pos: pos})
			}
		default:
			for _, succ := range bb.Term.Successors() {
				if !visited[succ] {
					visited[succ] = true
					queue = append(queue, succ)
				}
			}
		}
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
		// P109: Recognize Go stdlib `slices.Clone` and `maps.Clone` as producing
		// independent fresh storage when their element types contain no references.
		if isIndependentStdlibClone(fnObj, b.info.TypeOf(call)) {
			return true
		}
		if fs, found := b.reg.LookupFunc(fnObj.Pkg().Path(), fnObj.Name()); found && len(fs.Returns) > 0 {
			return fs.Returns[0].Mode == schema.ModeCopy && fs.Returns[0].BorrowsFrom == ""
		}
	}
	return false
}

// isIndependentStdlibClone reports whether fnObj is `slices.Clone` or `maps.Clone`
// instantiated with copyable (non-ref-bearing) element types (P109).
func isIndependentStdlibClone(fnObj *types.Func, resultType types.Type) bool {
	if fnObj == nil || fnObj.Pkg() == nil || resultType == nil {
		return false
	}
	switch fnObj.Pkg().Path() {
	case "slices":
		if fnObj.Name() == "Clone" {
			if sl, ok := types.Unalias(resultType).Underlying().(*types.Slice); ok {
				return !ContainsRefType(sl.Elem())
			}
		}
	case "maps":
		if fnObj.Name() == "Clone" {
			if mp, ok := types.Unalias(resultType).Underlying().(*types.Map); ok {
				return !ContainsRefType(mp.Key()) && !ContainsRefType(mp.Elem())
			}
		}
	}
	return false
}

func isCopyingConversion(dst, src types.Type) bool {
	if dst == nil || src == nil {
		return false
	}
	isString := func(t types.Type) bool {
		b, ok := types.Unalias(t).Underlying().(*types.Basic)
		return ok && b.Kind() == types.String
	}
	isByteOrRuneSlice := func(t types.Type) bool {
		sl, ok := types.Unalias(t).Underlying().(*types.Slice)
		if !ok {
			return false
		}
		eb, ok := types.Unalias(sl.Elem()).Underlying().(*types.Basic)
		return ok && (eb.Kind() == types.Uint8 || eb.Kind() == types.Int32)
	}
	return (isString(dst) && isByteOrRuneSlice(src)) || (isByteOrRuneSlice(dst) && isString(src))
}

func (b *builder) isFreshSliceExpr(expr ast.Expr) bool {
	u := unwrapParens(expr)
	if isNilIdent(u) {
		return true
	}
	switch e := u.(type) {
	case *ast.CompositeLit:
		return len(e.Elts) == 0
	case *ast.CallExpr:
		if tv, ok := b.info.Types[e.Fun]; ok && tv.IsType() {
			return len(e.Args) == 1 && isNilIdent(e.Args[0])
		}
		if id, ok := unwrapParens(e.Fun).(*ast.Ident); ok {
			if _, isBuiltin := b.info.ObjectOf(id).(*types.Builtin); isBuiltin && id.Name == "make" {
				return true
			}
		}
	}
	return false
}

func (b *builder) isCopyableSliceElem(expr ast.Expr) bool {
	if expr == nil || b.info == nil {
		return false
	}
	t := b.info.TypeOf(expr)
	if t == nil {
		return false
	}
	sl, ok := types.Unalias(t).Underlying().(*types.Slice)
	if !ok {
		return false
	}
	elem := sl.Elem()
	return !ContainsRefType(elem) && !b.isNonCopyableValueType(elem)
}

func (b *builder) isReadOnlyPlace(p Place) bool {
	if len(b.readOnlyPlaces) == 0 {
		return false
	}
	cur := LocalPlace(p.Base)
	if b.readOnlyPlaces[cur.Key()] {
		return true
	}
	for _, proj := range p.Projections {
		cur.Projections = append(cur.Projections, proj)
		if b.readOnlyPlaces[cur.Key()] {
			return true
		}
	}
	return false
}

func (b *builder) isReadOnlyPlacePrefix(p Place) bool {
	if len(b.readOnlyPlaces) == 0 || len(p.Projections) == 0 {
		return false
	}
	cur := LocalPlace(p.Base)
	if b.readOnlyPlaces[cur.Key()] {
		return true
	}
	for _, proj := range p.Projections[:len(p.Projections)-1] {
		cur.Projections = append(cur.Projections, proj)
		if b.readOnlyPlaces[cur.Key()] {
			return true
		}
	}
	return false
}

func (b *builder) emitReadOnlyPlaceWrite(pos token.Pos) {
	if b.scopedParam >= 0 {
		if b.fn.Locals[b.scopedParam].IsContainer {
			tmp := b.newTemp(b.fn.Locals[b.scopedParam].Type, KindRef, pos)
			b.fn.Locals[tmp].IsContainer = false
			b.emit(&StmtWrite{Place: LocalPlace(tmp), Pos: pos})
			return
		}
		b.emit(&StmtWrite{Place: LocalPlace(b.scopedParam), Pos: pos})
		return
	}
	for id := range b.readOnlyAliases {
		b.emit(&StmtWrite{Place: LocalPlace(id), Pos: pos})
		return
	}
}

// isFreshCloneStructReturn reports whether returning expr (e.g. `return d`)
// inside an `own.Clone(r, func(d Struct) Struct)` callback is safe because
// every reference-bearing field of `d` has been replaced with fresh storage (P109).
func (b *builder) isFreshCloneStructReturn(expr ast.Expr) bool {
	if !b.inCloneCallback || b.scopedParam < 0 {
		return false
	}
	p, ok := b.placeOf(expr)
	if !ok || len(p.Projections) != 0 || p.Base != b.scopedParam {
		return false
	}
	pt := b.fn.Locals[b.scopedParam].Type
	if pt == nil {
		return false
	}
	st, ok := types.Unalias(pt).Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if ContainsRefType(f.Type()) && !b.cloneClonedFields[f.Name()] {
			return false
		}
	}
	return true
}

func (b *builder) exprRootIsReadOnlyAlias(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	cur := unwrapParens(expr)
	for {
		if p, ok := b.placeOf(cur); ok && b.isReadOnlyPlace(p) {
			return true
		}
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
				if id, exists := b.vars[v]; exists && b.readOnlyAliases[id] {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
}

// exprCarriesReadOnlyRef reports whether expr evaluates to a reference-bearing
// value that aliases read-only storage (e.g. `*p`, `(*p)[1:]`, `box.s`),
// without falsely tainting fresh allocations like `make([]int, len(*p))` or
// `append([]int(nil), (*p)...)` (P41 / P36).
func (b *builder) exprCarriesReadOnlyRef(expr ast.Expr) bool {
	if (len(b.readOnlyAliases) == 0 && len(b.readOnlyPlaces) == 0) || expr == nil {
		return false
	}
	t := b.info.TypeOf(expr)
	if !ContainsRefType(t) {
		return false
	}
	// P159: Thread-safe shared handles (own.Shared, own.Mutex, own.RWMutex)
	// whose inner type cannot hold a borrow are safe to clone/return from scoped callbacks.
	if pkgPath, typeName, isPtr := namedTypeInfo(t); !isPtr && isOwnPkgPath(pkgPath) && (typeName == "Shared" || typeName == "Mutex" || typeName == "RWMutex") && !TypeCanHoldBorrow(t) {
		return false
	}
	switch e := unwrapParens(expr).(type) {
	case *ast.Ident:
		if e.Name == "_" {
			return false
		}
		if v, ok := b.info.ObjectOf(e).(*types.Var); ok {
			if id, exists := b.vars[v]; exists && b.readOnlyAliases[id] {
				return true
			}
		}
		return false
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return b.exprRootIsReadOnlyAlias(e.X)
		}
		return b.exprCarriesReadOnlyRef(e.X)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if b.exprCarriesReadOnlyRef(kv.Key) || b.exprCarriesReadOnlyRef(kv.Value) {
					return true
				}
			} else if b.exprCarriesReadOnlyRef(elt) {
				return true
			}
		}
		return false
	case *ast.CallExpr:
		if tv, ok := b.info.Types[e.Fun]; ok && tv.IsType() {
			if len(e.Args) > 0 && isCopyingConversion(tv.Type, b.info.TypeOf(e.Args[0])) {
				return false
			}
			return len(e.Args) > 0 && b.exprCarriesReadOnlyRef(e.Args[0])
		}
		if id, ok := unwrapParens(e.Fun).(*ast.Ident); ok {
			if _, isBuiltin := b.info.ObjectOf(id).(*types.Builtin); isBuiltin {
				switch id.Name {
				case "make", "len", "cap":
					return false
				case "new":
					// P112: Go 1.26+ `new(expr)` copies a value expression into a new pointer.
					if len(e.Args) == 1 {
						if tv, ok := b.info.Types[e.Args[0]]; ok && !tv.IsType() {
							return b.exprCarriesReadOnlyRef(e.Args[0])
						}
					}
					return false
				case "append":
					if len(e.Args) == 0 {
						return false
					}
					if b.exprCarriesReadOnlyRef(e.Args[0]) {
						return true
					}
					if b.isCopyableSliceElem(e.Args[0]) {
						return false
					}
					for _, arg := range e.Args[1:] {
						if b.exprCarriesReadOnlyRef(arg) {
							return true
						}
					}
					return false
				}
			}
		}
		if b.callReturnsIndependentCopy(e) {
			return false
		}
		if selExpr, ok := unwrapParens(e.Fun).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
				if b.exprCarriesReadOnlyRef(selExpr.X) {
					return true
				}
			}
		}
		for _, arg := range e.Args {
			if b.exprCarriesReadOnlyRef(arg) {
				return true
			}
		}
		return false
	case *ast.SliceExpr:
		return b.exprCarriesReadOnlyRef(e.X)
	case *ast.IndexExpr:
		if p, ok := b.placeOf(e); ok && b.isReadOnlyPlace(p) {
			return true
		}
		return b.exprCarriesReadOnlyRef(e.X)
	case *ast.SelectorExpr:
		if p, ok := b.placeOf(e); ok && b.isReadOnlyPlace(p) {
			return true
		}
		return b.exprCarriesReadOnlyRef(e.X)
	case *ast.StarExpr:
		if p, ok := b.placeOf(e); ok && b.isReadOnlyPlace(p) {
			return true
		}
		return b.exprCarriesReadOnlyRef(e.X)
	case *ast.TypeAssertExpr:
		return b.exprCarriesReadOnlyRef(e.X)
	default:
		return b.exprMentionsReadOnlyAlias(e)
	}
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
		k, _, _ := b.classifyTypeForBuilder(t)
		if k != KindOwned && k != KindMut {
			return false
		}
	}
	// P159: Thread-safe shared handles (own.Shared, own.Mutex, own.RWMutex)
	// whose inner type cannot hold a borrow are safe to clone/return from scoped callbacks.
	if pkgPath, typeName, isPtr := namedTypeInfo(t); !isPtr && isOwnPkgPath(pkgPath) && (typeName == "Shared" || typeName == "Mutex" || typeName == "RWMutex") && !TypeCanHoldBorrow(t) {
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
			if _, isLit := unwrapParens(e.X).(*ast.CompositeLit); isLit {
				return b.exprCarriesScopedRef(e.X)
			}
			return b.exprRootIsScopedAlias(e.X)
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
			if len(e.Args) > 0 && isCopyingConversion(tv.Type, b.info.TypeOf(e.Args[0])) {
				return false
			}
			return len(e.Args) > 0 && b.exprCarriesScopedRef(e.Args[0])
		}
		if id, ok := unwrapParens(e.Fun).(*ast.Ident); ok {
			if _, isBuiltin := b.info.ObjectOf(id).(*types.Builtin); isBuiltin {
				switch id.Name {
				case "make", "len", "cap":
					return false
				case "new":
					// P112: Go 1.26+ `new(expr)` copies a value expression into a new pointer.
					if len(e.Args) == 1 {
						if tv, ok := b.info.Types[e.Args[0]]; ok && !tv.IsType() {
							return b.exprCarriesScopedRef(e.Args[0])
						}
					}
					return false
				case "append":
					if len(e.Args) == 0 {
						return false
					}
					if b.exprCarriesScopedRef(e.Args[0]) {
						return true
					}
					if b.isCopyableSliceElem(e.Args[0]) {
						return false
					}
					for _, arg := range e.Args[1:] {
						if b.exprCarriesScopedRef(arg) {
							return true
						}
					}
					return false
				}
			}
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
		// P62: Check IIFEs (`(func() own.Mut[int] { return g })()`) and local
		// closure calls whose callee mentions/carries a scoped alias.
		if fl, ok := unwrapParens(e.Fun).(*ast.FuncLit); ok && b.exprMentionsScopedAlias(fl) {
			return true
		}
		if b.exprCarriesScopedRef(e.Fun) {
			return true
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
	case *ast.SliceExpr:
		return b.exprCarriesScopedRef(e.X)
	case *ast.IndexExpr:
		return b.exprCarriesScopedRef(e.X)
	case *ast.SelectorExpr:
		return b.exprCarriesScopedRef(e.X)
	case *ast.StarExpr:
		return b.exprCarriesScopedRef(e.X)
	case *ast.TypeAssertExpr:
		return b.exprCarriesScopedRef(e.X)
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
			return b.capturedOuter[id] || b.fn.Locals[id].IsGlobal
		default:
			return false
		}
	}
}

func (b *builder) checkScopedCallbackEscape(lhs, rhs ast.Expr, pos token.Pos) {
	if rhs == nil {
		return
	}
	// Propagate read-only taint when a ref-bearing local alias or struct field is
	// created from a read-only own.With / BorrowField parameter (e.g. `a := *p`
	// or `box.s = *p`, P08 / ev_p08_field_alias), without tainting fresh
	// allocations like `make([]int, len(*p))` (P41 / P36).
	if len(b.readOnlyAliases) > 0 || len(b.readOnlyPlaces) > 0 {
		if b.exprCarriesReadOnlyRef(rhs) {
			if p, ok := b.placeOf(lhs); ok {
				if len(p.Projections) == 0 {
					b.readOnlyAliases[p.Base] = true
					if b.branchDepth == 0 {
						b.fn.Locals[p.Base].Kind = KindRef
						b.fn.Locals[p.Base].IsContainer = false
					}
				} else {
					if b.readOnlyPlaces == nil {
						b.readOnlyPlaces = make(map[string]bool)
					}
					b.readOnlyPlaces[p.Key()] = true
				}
			}
		} else {
			if p, ok := b.placeOf(lhs); ok {
				if len(p.Projections) == 0 {
					// P152_b: Reassigning a read-only local alias (`s = []int{1, 2}`)
					// to fresh non-read-only storage clears its read-only taint and
					// restores its static Kind (any prior writes already emitted E004).
					if p.Base != b.scopedParam && b.readOnlyAliases[p.Base] {
						delete(b.readOnlyAliases, p.Base)
						if b.branchDepth == 0 {
							baseKind, _, _ := b.classifyTypeForBuilder(b.fn.Locals[p.Base].Type)
							b.fn.Locals[p.Base].Kind = baseKind
							b.fn.Locals[p.Base].IsContainer = (baseKind == KindRef || baseKind == KindMut) && isContainerType(b.fn.Locals[p.Base].Type, b.reg)
						}
					}
				} else if len(b.readOnlyPlaces) > 0 {
					delete(b.readOnlyPlaces, p.Key())
				}
			}
		}
	}
	if b.scopedParam < 0 {
		return
	}
	// P129_b: Track local aliases of outer slice/map/pointer variables inside a
	// scoped callback (`local := dst; local[0] = g`) as outer write targets.
	if p, ok := b.placeOf(lhs); ok && len(p.Projections) == 0 && p.Base != b.scopedParam && !b.fn.Locals[p.Base].IsParam {
		if ContainsRefType(b.info.TypeOf(rhs)) && b.isOuterWriteTarget(rhs) {
			if b.capturedOuter == nil {
				b.capturedOuter = make(map[LocalID]bool)
			}
			b.capturedOuter[p.Base] = true
		} else if b.capturedOuter[p.Base] && b.branchDepth == 0 {
			delete(b.capturedOuter, p.Base)
		}
	}
	if !b.exprCarriesScopedRef(rhs) {
		if p, ok := b.placeOf(lhs); ok && len(p.Projections) == 0 && p.Base != b.scopedParam {
			delete(b.scopedAliases, p.Base)
		}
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

// expandFieldPath expands a Go struct field selection (including promoted
// fields from embedded structs, e.g. `o.A` -> `["Inner", "A"]`, P53).
// throughPtr is true if any intermediate embedded struct is a pointer.
func expandFieldPath(sel *types.Selection) (path []string, throughPtr bool) {
	if sel == nil || sel.Kind() != types.FieldVal {
		return nil, false
	}
	idxs := sel.Index()
	if len(idxs) <= 1 {
		return []string{sel.Obj().Name()}, false
	}
	curType := sel.Recv()
	if ptr, ok := types.Unalias(curType).(*types.Pointer); ok {
		curType = ptr.Elem()
	}
	path = make([]string, 0, len(idxs))
	for i, idx := range idxs {
		st, ok := types.Unalias(curType).Underlying().(*types.Struct)
		if !ok || idx >= st.NumFields() {
			return []string{sel.Obj().Name()}, throughPtr
		}
		f := st.Field(idx)
		path = append(path, f.Name())
		ft := types.Unalias(f.Type())
		if i < len(idxs)-1 {
			if ptr, isPtr := ft.(*types.Pointer); isPtr {
				throughPtr = true
				curType = ptr.Elem()
			} else {
				curType = ft
			}
		}
	}
	return path, throughPtr
}

// placeFieldPath extracts the sequence of ProjField names on p, returning nil
// if p contains any non-field projection (index or deref).
func placeFieldPath(p Place) []string {
	if len(p.Projections) == 0 {
		return nil
	}
	fields := make([]string, 0, len(p.Projections))
	for _, proj := range p.Projections {
		if proj.Kind != ProjField {
			return nil
		}
		fields = append(fields, proj.Field)
	}
	return fields
}

// writeTargetPlaceOf resolves an assignment/mutation LHS expression to a Place,
// additionally recognizing writes through own.Shared.Deref() / own.Ref.Deref()
// (e.g. `s.Deref()["count"] = 1`, `s.Clone().Deref()[0] = 77`, or `delete(s.Deref(), "k")`).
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
	case *ast.SliceExpr:
		// P131: Subslice expressions like `(*p)[:1]` or `sh.Deref()[:1]` alias
		// the underlying slice backing storage for `clear`/`copy`/`append`.
		if base, ok := b.writeTargetPlaceOf(e.X); ok {
			return base, true
		}
	case *ast.SelectorExpr:
		if sel, ok := b.info.Selections[e]; ok && sel.Kind() == types.FieldVal {
			if base, ok := b.writeTargetPlaceOf(e.X); ok {
				fields, _ := expandFieldPath(sel)
				for _, f := range fields {
					base = base.WithField(f)
				}
				return base, true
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
					// P60: Also handle call receivers like `s.Clone().Deref()[0] = 77`.
					if recvPlace, ok := b.resolveOrMaterializePlace(selExpr.X); ok {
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
		if isPkgGlobalVar(v) {
			id := b.ensureGlobalVar(v, e.Pos())
			return LocalPlace(id), true
		}
		return Place{}, false

	case *ast.SelectorExpr:
		if sel, ok := b.info.Selections[e]; ok && sel.Kind() == types.FieldVal {
			if base, ok := b.placeOf(e.X); ok {
				fields, _ := expandFieldPath(sel)
				for _, f := range fields {
					base = base.WithField(f)
				}
				return base, true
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
		wasTerminated := b.isTerminated()
		if !wasTerminated {
			b.recordDeferredToBlock(labelBB)
			b.terminate(&TermGoto{Target: labelBB})
		}
		b.cur = labelBB
		if b.loweredBlocks == nil {
			b.loweredBlocks = make(map[BlockID]bool)
		}
		b.loweredBlocks[labelBB] = true
		if wasTerminated {
			// P165 / P140: Previous block ended in return/goto/panic, so only
			// deferred borrows/effects flowing into labelBB via explicit jumps
			// are live at labelBB.
			b.escapedBorrows = append([]LocalID(nil), b.blockEscaped[labelBB]...)
			b.deferredEffects = append([]deferredEffect(nil), b.blockDeferredEffects[labelBB]...)
			b.deferredNamedAssigns = append([]deferredNamedAssign(nil), b.blockDeferredNamed[labelBB]...)
		} else {
			b.mergeDeferredFromBlock(labelBB)
		}
		b.lowerStmt(s.Stmt, s.Label.Name)
	case *ast.SendStmt:
		b.lowerSendStmt(s)
	case *ast.EmptyStmt:
		// no-op
	}
}

func (b *builder) emitGenericStaticForExpr(expr ast.Expr, reason string, pos token.Pos) {
	if !b.treatTypeParamsOwned || expr == nil {
		return
	}
	for _, tp := range allTypeParamsInExpr(expr, b.info) {
		b.emit(&StmtGenericBoundError{
			Kind:      GenericStaticRequired,
			FuncName:  reason,
			TypeParam: tp.Obj().Name(),
			TypeArg:   tp.Obj().Name(),
			Pos:       pos,
		})
	}
}

func (b *builder) lowerSendStmt(s *ast.SendStmt) {
	b.lowerExpr(s.Chan)
	b.emitGenericStaticForExpr(s.Value, "chan send", s.Pos())
	valType := b.info.TypeOf(s.Value)
	if b.scopedParam >= 0 && ContainsRefType(valType) && b.exprCarriesScopedRef(s.Value) {
		b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: s.Pos()})
	}
	valKind, _, _ := classifyType(valType, b.reg)
	if p, ok := b.placeOf(s.Value); ok {
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(s.Value)
		}
		// P102: Sending a closure variable that captures a local KindOwned value
		// (e.g. `f := func(v int) { x.Set(v) }; ch <- f`) escapes a reference to `x`.
		if len(p.Projections) == 0 {
			if ce, hasCE := b.closureEffects[p.Base]; hasCE {
				var caps []Place
				for _, cp := range b.closureCapturedOwnedPlaces(ce) {
					btmp := b.newTemp(nil, KindRef, s.Value.Pos())
					b.addBorrow(btmp, cp, BorrowShared, s.Value.Pos())
					caps = append(caps, LocalPlace(btmp))
				}
				if len(caps) > 0 {
					b.emit(&StmtSpawn{Captured: caps, ViaChannel: true, Pos: s.Pos()})
				}
			}
		}
		effKind := b.fn.Locals[p.Base].Kind
		if len(p.Projections) > 0 {
			effKind = valKind
		}
		if effKind == KindRef || effKind == KindMut || ((len(p.Projections) == 0 || TypeCanHoldBorrow(valType)) && b.localHoldsBorrow(p.Base)) {
			if (effKind == KindRef || effKind == KindMut) && len(p.Projections) == 0 && b.fn.Locals[p.Base].Kind != KindRef && b.fn.Locals[p.Base].Kind != KindMut {
				b.fn.Locals[p.Base].Kind = effKind
			}
			b.emit(&StmtSpawn{Captured: []Place{p}, ViaChannel: true, Pos: s.Pos()})
			if effKind == KindOwned {
				b.emit(&StmtMove{Place: p, Reason: "chan<-", Pos: s.Value.Pos()})
			} else {
				b.emit(&StmtRead{Place: p, Pos: s.Value.Pos()})
			}
			return
		}
		if effKind == KindOwned {
			if b.treatTypeParamsOwned {
				b.emit(&StmtSpawn{Captured: []Place{p}, ViaChannel: true, Pos: s.Pos()})
			}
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
	// P35: Unwrap inline `any(x.BorrowMut())` / composite-boxed borrows on channel send.
	if p, _, hasBorrow := b.resolveBorrowArg(s.Value); hasBorrow {
		b.emit(&StmtSpawn{Captured: []Place{p}, ViaChannel: true, Pos: s.Pos()})
		b.emit(&StmtRead{Place: p, Pos: s.Value.Pos()})
		return
	}
	// P59: Reject sending an inline closure literal capturing a local borrow over a channel.
	if fl, ok := unwrapParens(s.Value).(*ast.FuncLit); ok && fl.Body != nil {
		b.buildClosureFunc(fl)
		var caps []Place
		seenCap := make(map[LocalID]bool)
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok || ident.Name == "_" {
				return true
			}
			if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
				if id, exists := b.vars[v]; exists && !seenCap[id] {
					if b.localHoldsBorrow(id) {
						seenCap[id] = true
						caps = append(caps, LocalPlace(id))
					} else if b.fn.Locals[id].Kind == KindOwned {
						seenCap[id] = true
						btmp := b.newTemp(nil, KindRef, ident.Pos())
						b.addBorrow(btmp, LocalPlace(id), BorrowShared, ident.Pos())
						caps = append(caps, LocalPlace(btmp))
					}
				}
			}
			return true
		})
		if len(caps) > 0 {
			b.emit(&StmtSpawn{Captured: caps, ViaChannel: true, Pos: s.Pos()})
		}
		return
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
			// P130_b: Check scoped callback escape on multi-value `var g2, _ = passthrough(g)`.
			for _, ident := range vs.Names {
				if ident.Name == "_" {
					continue
				}
				if ContainsRefType(b.info.TypeOf(ident)) {
					b.checkScopedCallbackEscape(ident, vs.Values[0], s.Pos())
				}
			}
			b.lowerMultiRHS(vs.Values[0], targets, s.Pos())
			continue
		}

		for i := 0; i < len(vs.Names) && i < len(vs.Values); i++ {
			b.checkScopedCallbackEscape(vs.Names[i], vs.Values[i], s.Pos())
			if targets[i] != nil {
				b.checkGenericInterfaceConversion(b.fn.Locals[targets[i].Base].Type, b.info.TypeOf(vs.Values[i]), vs.Values[i].Pos())
			}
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
			if b.isReadOnlyPlace(p) || (b.readOnlyAliases[p.Base] && p.Base != b.scopedParam && len(p.Projections) > 0) {
				b.emitReadOnlyPlaceWrite(s.Pos())
			}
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
			// P62: Check scoped callback escape on multi-value RHS assignments
			// (e.g. `escaped, _ = passthrough(g)` inside `WithLock`).
			if ContainsRefType(b.info.TypeOf(lhs)) {
				b.checkScopedCallbackEscape(lhs, s.Rhs[0], s.Pos())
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
			// P135: Reject escaping a raw pointer from `m.Ptr()` via parallel
			// assignment (`p, _ := m.Ptr(), 0`).
			if mp, ok := b.mutPtrCallPlace(rhs); ok {
				b.emit(&StmtRawPtrEscape{Place: mp, Pos: rhs.Pos()})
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
			if b.fn.Locals[lhsPlace.Base].IsGlobal {
				b.checkGlobalClosureOrMethodEscape(s.Rhs[i], s.Pos())
				b.emitGenericStaticForExpr(s.Rhs[i], "package global", s.Pos())
			}
			if len(lhsPlace.Projections) > 0 {
				// P131_b: Parallel assignment into a read-only place (`box.S[0], _ = 88, 0`).
				if b.isReadOnlyPlacePrefix(lhsPlace) || (b.readOnlyAliases[lhsPlace.Base] && lhsPlace.Base != b.scopedParam) {
					b.emitReadOnlyPlaceWrite(s.Pos())
				}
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
				b.upgradeLocalKind(lhsPlace.Base, srcKind)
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
		// P138: Map key ownership & borrow tracking for `m[key] = val`.
		handledMapKey := false
		if idxExpr, ok := unwrapParens(lhs).(*ast.IndexExpr); ok {
			if xt := b.info.TypeOf(idxExpr.X); xt != nil {
				if _, isMap := types.Unalias(xt).Underlying().(*types.Map); isMap {
					if mp, okM := b.placeOf(idxExpr.X); okM {
						b.lowerIndexSubexprs(idxExpr.X)
						b.lowerMapKeyStore(mp, idxExpr.Index, s.Pos())
						handledMapKey = true
					}
				}
			}
		}
		if !handledMapKey {
			b.lowerIndexSubexprs(lhs)
		}
		lhsPlace, ok := b.writeTargetPlaceOf(lhs)
		if !ok {
			// P90: Self-append through Mut.Ptr (`*ms.Ptr() = append(*ms.Ptr(), ...)`)
			// writes the updated slice header directly back into `*ms.Ptr()`, so
			// neither `*ms.Ptr()` escapes.
			isSelfMutPtrAppend := false
			if lhsMut, okL := b.mutPtrDerefPlace(lhs); okL {
				if call, okR := unwrapParens(rhs).(*ast.CallExpr); okR && len(call.Args) >= 1 {
					if id, okF := unwrapParens(call.Fun).(*ast.Ident); okF && id.Name == "append" {
						if rhsMut, okA := b.mutPtrDerefPlace(call.Args[0]); okA && lhsMut.Key() == rhsMut.Key() {
							isSelfMutPtrAppend = true
						}
					}
				}
			}
			b.lowerExpr(lhs)
			b.checkGlobalBorrowEscape(rhs, s.Pos())
			prevEsc := b.inEscaping
			if !isSelfMutPtrAppend && ContainsRefType(b.info.TypeOf(rhs)) {
				b.inEscaping = true
			}
			b.lowerExpr(rhs)
			b.inEscaping = prevEsc
			continue
		}
		if b.fn.Locals[lhsPlace.Base].IsGlobal {
			b.checkGlobalClosureOrMethodEscape(rhs, s.Pos())
			b.emitGenericStaticForExpr(rhs, "package global", s.Pos())
		}
		if len(lhsPlace.Projections) == 0 {
			delete(b.errGuards, lhsPlace.Base)
			b.checkGenericInterfaceConversion(b.fn.Locals[lhsPlace.Base].Type, b.info.TypeOf(rhs), rhs.Pos())
		}
		if len(lhsPlace.Projections) > 0 {
			// P109: In `own.Clone(r, func(d Struct) Struct)`, replacing a struct
			// field on `d` with fresh storage (`d.Tags = slices.Clone(d.Tags)`)
			// clears that field's read-only taint and marks it freshly cloned.
			if b.inCloneCallback && b.scopedParam >= 0 && lhsPlace.Base == b.scopedParam &&
				len(lhsPlace.Projections) == 1 && lhsPlace.Projections[0].Kind == ProjField &&
				!b.exprCarriesScopedRef(rhs) {
				fieldName := lhsPlace.Projections[0].Field
				delete(b.readOnlyPlaces, lhsPlace.Key())
				b.cloneClonedFields[fieldName] = true
			}
			// P48: Storing a local borrow through `*p = x.Borrow()` inside a
			// Mutex/RWMutex lock callback escapes the borrow into shared state.
			if b.inMutexLock && b.scopedParam >= 0 && lhsPlace.Base == b.scopedParam {
				if bp, _, hasBorrow := b.resolveBorrowArg(rhs); hasBorrow {
					b.emit(&StmtSpawn{Captured: []Place{bp}, EscapeCallee: "Mutex", Pos: s.Pos()})
				}
			}
			// ev_p08_field_alias: Writing through a read-only slice/map/pointer
			// field or local alias (e.g. `box.s = *p; box.s[0] = 9` or `s := *p; s[0] = 9`).
			if b.isReadOnlyPlacePrefix(lhsPlace) || (b.readOnlyAliases[lhsPlace.Base] && lhsPlace.Base != b.scopedParam) {
				b.emitReadOnlyPlaceWrite(s.Pos())
			}
			// P111: Recognize projected self-append (`s[0] = append(s[0], ...)` or
			// `m["a"] = append(m["a"], ...)`) so `lowerUserCall` receives `&lhsPlace`
			// as target and updates the inner slice header in place without moving it.
			if call, ok := unwrapParens(rhs).(*ast.CallExpr); ok && len(call.Args) >= 1 {
				if id, ok := unwrapParens(call.Fun).(*ast.Ident); ok {
					if bi, ok := b.info.ObjectOf(id).(*types.Builtin); ok && bi.Name() == "append" {
						if exprSamePlaceAST(lhs, call.Args[0]) {
							b.lowerCall(call, []*Place{&lhsPlace})
							b.emit(&StmtWrite{Place: lhsPlace, Pos: s.Pos()})
							continue
						}
					}
				}
			}
			// Struct field, deref, or slice/map index write: s.A = v or sl[i] = v.
			rhsKind, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(rhs))
			// P26: Assigning a closure or closure local into a struct field (`h.fn = func()...`).
			if lhsPlace.Projections[len(lhsPlace.Projections)-1].Kind == ProjField {
				if fl, ok := unwrapParens(rhs).(*ast.FuncLit); ok && fl.Body != nil {
					prevClosures := len(b.closures)
					b.buildClosureFunc(fl)
					if len(b.closures) > prevClosures {
						summary := b.summarizeClosure(fl, b.closures[prevClosures])
						// P126: Attach any local borrow captured by `h.fn = func() { ... r.Deref() ... }`
						// onto `h` (`lhsPlace.Base`) so dropping `x` or returning `h` triggers E006/E007.
						seenCap := make(map[LocalID]bool)
						ast.Inspect(fl.Body, func(n ast.Node) bool {
							id, ok := n.(*ast.Ident)
							if !ok || id.Name == "_" {
								return true
							}
							if v, ok := b.info.ObjectOf(id).(*types.Var); ok {
								if cid, exists := b.vars[v]; exists && !seenCap[cid] {
									ck := b.fn.Locals[cid].Kind
									if ck == KindRef || ck == KindMut {
										seenCap[cid] = true
										bk := BorrowShared
										if ck == KindMut {
											bk = BorrowMut
										}
										b.addReborrowMerge(lhsPlace.Base, cid, bk, id.Pos(), true)
										if summary.capturedBorrows == nil {
											summary.capturedBorrows = make(map[string]bool)
										}
										summary.capturedBorrows[LocalPlace(cid).Key()] = true
									}
								}
							}
							return true
						})
						if len(summary.mustDrops) > 0 || len(summary.mayDrops) > 0 || len(summary.ownershipIntakes) > 0 || len(summary.writes) > 0 || len(summary.reads) > 0 || len(summary.returnedOrigins) > 0 {
							if b.fieldClosureEffects == nil {
								b.fieldClosureEffects = make(map[string]closureEffectSummary)
							}
							b.fieldClosureEffects[lhsPlace.Key()] = summary
						}
					}
					b.emit(&StmtInit{Target: lhsPlace, Pos: s.Pos()})
					b.emit(&StmtWrite{Place: lhsPlace, Pos: s.Pos()})
					continue
				}
				if sp, ok := b.placeOf(rhs); ok && len(sp.Projections) == 0 {
					if ce, hasCE := b.closureEffects[sp.Base]; hasCE {
						if b.fieldClosureEffects == nil {
							b.fieldClosureEffects = make(map[string]closureEffectSummary)
						}
						b.fieldClosureEffects[lhsPlace.Key()] = ce
					}
				}
			}
			// P21: Storing an owned value into an interface field of a struct
			// (e.g. `box.V = own.New(1)`) makes the struct move-only.
			if lhsPlace.Projections[len(lhsPlace.Projections)-1].Kind == ProjField && isInterfaceType(b.info.TypeOf(lhs)) {
				isOwnedRHS := rhsKind == KindOwned
				if !isOwnedRHS {
					if sp, ok := b.placeOf(rhs); ok && len(sp.Projections) == 0 && b.fn.Locals[sp.Base].Kind == KindOwned {
						isOwnedRHS = true
					}
				}
				if isOwnedRHS && b.fn.Locals[lhsPlace.Base].Kind == KindCopy {
					b.fn.Locals[lhsPlace.Base].Kind = KindOwned
				}
			}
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
			// P144: Allow schema/directive calls returning borrows into a projected
			// field (`p.A = FirstRef(a)` / `p.A = b1.Bytes()`) to merge borrow origins
			// onto `lhsPlace.Base` via `tryLowerSchemaCall`.
			if call, isCall := unwrapParens(rhs).(*ast.CallExpr); isCall {
				if b.tryLowerSchemaCall(call, []*Place{&lhsPlace}) {
					b.emit(&StmtWrite{Place: lhsPlace, Pos: s.Pos()})
					continue
				}
			}
			// P95: Catch storing a boxed/wrapped local borrow (`dst[0] = any(local.Borrow())`
			// or `dst[0] = own.New(local.Borrow())`) into an out-parameter slot.
			if bp, bk, hasBorrow := b.resolveBorrowArg(rhs); hasBorrow {
				b.emit(&StmtReborrow{
					LoanID:       -1,
					Target:       lhsPlace.Base,
					Source:       bp.Base,
					Kind:         bk,
					Merge:        true,
					WriteThrough: true,
					Pos:          s.Pos(),
				})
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

// checkGlobalClosureOrMethodEscape rejects storing a closure capturing local
// borrows/owned values or a bound method value on a borrow into a package global.
func (b *builder) checkGlobalClosureOrMethodEscape(rhs ast.Expr, pos token.Pos) bool {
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
				if id, exists := b.vars[v]; exists && !b.fn.Locals[id].IsGlobal && !seen[id] {
					seen[id] = true
					k := b.fn.Locals[id].Kind
					if k == KindRef || k == KindMut {
						caps = append(caps, LocalPlace(id))
					} else if k == KindOwned {
						// P102: Storing a closure capturing a local KindOwned value into a
						// package global escapes a live reference to `x`.
						btmp := b.newTemp(nil, KindRef, ident.Pos())
						b.addBorrow(btmp, LocalPlace(id), BorrowShared, ident.Pos())
						caps = append(caps, LocalPlace(btmp))
					}
				}
			}
			return true
		})
		if len(caps) > 0 {
			b.emit(&StmtSpawn{Captured: caps, EscapeCallee: "package global", Pos: pos})
		}
		return true
	}
	// P102 / P119: Reject storing or passing a closure variable capturing a
	// local KindOwned value or local borrow into a package global / 'static sink.
	if p, ok := b.placeOf(u); ok && len(p.Projections) == 0 && !b.fn.Locals[p.Base].IsGlobal {
		if ce, hasCE := b.closureEffects[p.Base]; hasCE {
			var caps []Place
			seenCap := make(map[LocalID]bool)
			for _, cp := range b.closureCapturedOwnedPlaces(ce) {
				if b.fn.Locals[cp.Base].IsGlobal || seenCap[cp.Base] {
					continue
				}
				seenCap[cp.Base] = true
				btmp := b.newTemp(nil, KindRef, pos)
				b.addBorrow(btmp, cp, BorrowShared, pos)
				caps = append(caps, LocalPlace(btmp))
			}
			for _, list := range [][]Place{ce.reads, ce.writes} {
				for _, cp := range list {
					if b.fn.Locals[cp.Base].IsGlobal || seenCap[cp.Base] {
						continue
					}
					k := b.fn.Locals[cp.Base].Kind
					if k == KindRef || k == KindMut || b.localHoldsBorrow(cp.Base) {
						seenCap[cp.Base] = true
						caps = append(caps, LocalPlace(cp.Base))
					}
				}
			}
			if len(caps) > 0 {
				b.emit(&StmtSpawn{Captured: caps, EscapeCallee: "package global", Pos: pos})
				return true
			}
		}
	}
	// P59: Reject assigning a bound method value on a borrow (e.g. `GlobalRead = r.Deref`)
	// into a package-level global variable.
	if selExpr, ok := u.(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if rp, ok := b.placeOf(selExpr.X); ok && !b.fn.Locals[rp.Base].IsGlobal && b.localHoldsBorrow(rp.Base) {
				b.emit(&StmtSpawn{Captured: []Place{rp}, EscapeCallee: "package global", Pos: pos})
				return true
			}
		}
	}
	return false
}

// checkGlobalBorrowEscape rejects assigning a local borrow (`own.Ref`/`own.Mut`)
// or a closure capturing a local borrow into a package-level global variable.
func (b *builder) checkGlobalBorrowEscape(rhs ast.Expr, pos token.Pos) {
	if b.checkGlobalClosureOrMethodEscape(rhs, pos) {
		return
	}
	if p, _, hasBorrow := b.resolveBorrowArg(rhs); hasBorrow {
		b.emit(&StmtSpawn{Captured: []Place{p}, EscapeCallee: "package global", Pos: pos})
		return
	}
	rhsKind, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(rhs))
	if p, ok := b.placeOf(rhs); ok {
		effKind := b.fn.Locals[p.Base].Kind
		if len(p.Projections) > 0 {
			effKind = rhsKind
		}
		if effKind == KindRef || effKind == KindMut || (b.treatTypeParamsOwned && effKind == KindOwned) {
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
	if len(srcPlace.Projections) > 0 {
		// P162: For projected sources (e.g. `dst.R = src.R` where `src` is a
		// mixed struct holding both Own and Ref fields), classify the projected
		// field type instead of inheriting the outer struct's KindOwned.
		if ft := ResolvePlaceType(b.fn, srcPlace); ft != nil {
			srcKind, _, _ = b.classifyTypeForBuilder(ft)
		}
	}
	if srcKind == KindRef || srcKind == KindMut {
		bkind := BorrowShared
		if srcKind == KindMut {
			bkind = BorrowMut
		}
		b.emit(&StmtRead{Place: srcPlace, Pos: pos})
		// P95 / P106: Propagate borrow origins into lhsPlace.Base with WriteThrough
		// (catching local borrows stored into out-parameters) without downgrading a
		// writable pointer slot (`*own.Ref[T]` or `*View`) to non-container KindRef.
		b.emit(&StmtReborrow{
			LoanID:       -1,
			Target:       lhsPlace.Base,
			Source:       srcPlace.Base,
			Kind:         bkind,
			Merge:        true,
			WriteThrough: true,
			Pos:          pos,
		})
	} else if srcKind == KindOwned {
		if b.localHoldsBorrow(srcPlace.Base) {
			b.emit(&StmtReborrow{
				LoanID:       -1,
				Target:       lhsPlace.Base,
				Source:       srcPlace.Base,
				Kind:         b.borrowKindOfLocal(srcPlace.Base),
				Merge:        true,
				WriteThrough: true,
				Pos:          pos,
			})
		}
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
	// Comma-ok map lookup: `v, ok := m[k]` — preserve borrow origins stored in m
	// and move owned/mut elements (P51) without tainting scalar values (P89).
	if idxExpr, ok := rhs.(*ast.IndexExpr); ok {
		b.lowerExpr(idxExpr.Index)
		if srcPlace, hasSrc := b.placeOf(idxExpr.X); hasSrc {
			elemKind := KindCopy
			if len(targets) > 0 && targets[0] != nil {
				elemKind = b.fn.Locals[targets[0].Base].Kind
			}
			if elemKind == KindOwned || elemKind == KindMut {
				b.emit(&StmtMove{Place: srcPlace.WithIndex(), Reason: "map lookup", Pos: pos})
			} else {
				b.emit(&StmtRead{Place: srcPlace, Pos: pos})
			}
			if len(targets) > 0 && targets[0] != nil {
				srcKind := b.fn.Locals[srcPlace.Base].Kind
				tgtLoc := b.fn.Locals[targets[0].Base]
				tgtKind := tgtLoc.Kind
				if tgtKind == KindRef || tgtKind == KindMut || ((srcKind == KindRef || srcKind == KindMut) && ContainsRefType(tgtLoc.Type)) {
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

// typeMayCarryOwnHandle reports whether values of type t could hold an own.*
// handle or schema-owned/borrowed value (directly, via an interface, or inside
// a composite/container type). Concrete copyable types like `int`, `string`,
// `[]int`, or `map[string]int` return false so asserting `any` to them neither
// moves an owned/mut interface nor taints them as read-only borrows (P152/P153).
func typeMayCarryOwnHandle(t types.Type, reg *schema.Registry) bool {
	return typeMayCarryOwnHandleVisited(t, reg, make(map[types.Type]bool))
}

func typeMayCarryOwnHandleVisited(t types.Type, reg *schema.Registry, visited map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if visited[t] {
		return false
	}
	visited[t] = true
	if named, ok := t.(*types.Named); ok {
		if _, _, _, matched := classifyNamed(named, reg); matched {
			return true
		}
		if named.TypeArgs() != nil {
			for i := 0; i < named.TypeArgs().Len(); i++ {
				if typeMayCarryOwnHandleVisited(named.TypeArgs().At(i), reg, visited) {
					return true
				}
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Interface, *types.TypeParam, *types.Signature:
		return true
	case *types.Slice:
		return typeMayCarryOwnHandleVisited(u.Elem(), reg, visited)
	case *types.Array:
		return typeMayCarryOwnHandleVisited(u.Elem(), reg, visited)
	case *types.Pointer:
		return typeMayCarryOwnHandleVisited(u.Elem(), reg, visited)
	case *types.Chan:
		return typeMayCarryOwnHandleVisited(u.Elem(), reg, visited)
	case *types.Map:
		return typeMayCarryOwnHandleVisited(u.Key(), reg, visited) || typeMayCarryOwnHandleVisited(u.Elem(), reg, visited)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if typeMayCarryOwnHandleVisited(u.Field(i).Type(), reg, visited) {
				return true
			}
		}
	}
	return false
}

func (b *builder) assignTypeAssertInto(srcPlace Place, target *Place, pos token.Pos) {
	srcKind := b.fn.Locals[srcPlace.Base].Kind
	tgtLoc := b.fn.Locals[target.Base]
	tgtKind := tgtLoc.Kind
	// P125: Preserve bound method values / closure effects across interface
	// boxing and type assertions (`var a any = x.Set; a.(func(int))(99)`).
	if len(srcPlace.Projections) == 0 && len(target.Projections) == 0 {
		if mvs, hasMV := b.methodVals[srcPlace.Base]; hasMV {
			b.methodVals[target.Base] = append([]boundMethodVal(nil), mvs...)
		}
		if mes, hasME := b.methodExprs[srcPlace.Base]; hasME {
			b.methodExprs[target.Base] = append([]boundMethodExpr(nil), mes...)
		}
		if ce, hasCE := b.closureEffects[srcPlace.Base]; hasCE {
			b.closureEffects[target.Base] = ce
		}
	}
	// P130: Propagate scopedAliases across type assertions (if-comma-ok,
	// type switches, and multi-value var decls).
	if b.scopedParam >= 0 && b.scopedAliases[srcPlace.Base] && (ContainsRefType(tgtLoc.Type) || tgtKind == KindOwned || tgtKind == KindMut || tgtKind == KindRef) {
		if b.scopedAliases == nil {
			b.scopedAliases = make(map[LocalID]bool)
		}
		b.scopedAliases[target.Base] = true
	}
	// P131_b: Propagate read-only taint when asserting out of a read-only
	// projected field (`box.A = *p; switch v := box.A.(type) { case []int: ... }`).
	srcIsReadOnly := b.readOnlyAliases[srcPlace.Base] || b.isReadOnlyPlace(srcPlace)
	if srcIsReadOnly && ContainsRefType(tgtLoc.Type) {
		if b.readOnlyAliases == nil {
			b.readOnlyAliases = make(map[LocalID]bool)
		}
		b.readOnlyAliases[target.Base] = true
		b.fn.Locals[target.Base].Kind = KindRef
		b.fn.Locals[target.Base].IsContainer = false
	}
	tgtCanCarry := typeMayCarryOwnHandle(tgtLoc.Type, b.reg)
	if tgtKind == KindRef || tgtKind == KindMut || ((srcKind == KindRef || srcKind == KindMut) && (tgtCanCarry || (srcIsReadOnly && ContainsRefType(tgtLoc.Type)))) {
		if tgtKind == KindCopy && (srcKind == KindRef || srcKind == KindMut) {
			if srcIsReadOnly {
				if b.readOnlyAliases == nil {
					b.readOnlyAliases = make(map[LocalID]bool)
				}
				b.readOnlyAliases[target.Base] = true
			}
			b.upgradeLocalKind(target.Base, srcKind)
		}
		b.emit(&StmtAssign{
			Target: *target,
			Source: srcPlace,
			IsMove: srcKind == KindMut || tgtKind == KindMut,
			Pos:    pos,
		})
		return
	}
	if tgtKind == KindOwned || (srcKind == KindOwned && tgtCanCarry) {
		if tgtKind == KindCopy && srcKind == KindOwned {
			b.fn.Locals[target.Base].Kind = KindOwned
		}
		// P21: Asserting an interface (e.g. `any`) to a move-only owned type
		// consumes/moves the interface value so it cannot be downcast twice.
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

// lowerMapKeyStore handles storing a key expression into a map (`m[key] = val`):
// moves KindOwned / KindMut keys and attaches KindRef / KindMut borrow origins
// onto the map container so dangling/aliased map keys are caught (P138).
func (b *builder) lowerMapKeyStore(mapPlace Place, keyExpr ast.Expr, pos token.Pos) {
	keyType := b.info.TypeOf(keyExpr)
	keyKind, _, _ := b.classifyTypeForBuilder(keyType)
	if kp, ok := b.placeOf(keyExpr); ok {
		if len(kp.Projections) > 0 {
			b.lowerIndexSubexprs(keyExpr)
		}
		effKind := b.fn.Locals[kp.Base].Kind
		if len(kp.Projections) > 0 {
			effKind = keyKind
		}
		if effKind == KindMut {
			b.emit(&StmtReborrow{
				LoanID: -1,
				Target: mapPlace.Base,
				Source: kp.Base,
				Kind:   BorrowMut,
				Merge:  true,
				Pos:    pos,
			})
			b.emit(&StmtMove{Place: kp, Reason: "map key", Pos: keyExpr.Pos()})
			return
		}
		if effKind == KindRef || b.localHoldsBorrow(kp.Base) {
			b.addReborrowMerge(mapPlace.Base, kp.Base, b.borrowKindOfLocal(kp.Base), pos, true)
			if effKind == KindOwned {
				b.emit(&StmtMove{Place: kp, Reason: "map key", Pos: keyExpr.Pos()})
			} else {
				b.emit(&StmtRead{Place: kp, Pos: keyExpr.Pos()})
			}
			return
		}
		if effKind == KindOwned {
			b.emit(&StmtMove{Place: kp, Reason: "map key", Pos: keyExpr.Pos()})
			return
		}
		b.emit(&StmtRead{Place: kp, Pos: keyExpr.Pos()})
		return
	}
	if keyKind == KindRef || keyKind == KindMut {
		if kp, ok := b.resolveOrMaterializePlace(keyExpr); ok {
			bk := BorrowShared
			if keyKind == KindMut {
				bk = BorrowMut
			}
			b.addReborrowMerge(mapPlace.Base, kp.Base, bk, pos, true)
			return
		}
	}
	if bp, bk, hasBorrow := b.resolveBorrowArg(keyExpr); hasBorrow {
		b.addReborrowMerge(mapPlace.Base, bp.Base, bk, pos, true)
	}
	b.lowerValueArg(keyExpr, "map key")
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
		if mvs, hasMV := b.methodVals[p.Base]; hasMV && len(mvs) == 1 {
			mv := mvs[0]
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
			// P19/P20/P101/P141: Keep the deferred closure (if it captures borrows),
			// any borrow arguments, and any captured KindOwned locals read/written
			// (not unconditionally dropped) by the closure live until function exit,
			// and replay closure reads/writes in LIFO order.
			namedSet := make(map[LocalID]bool, len(b.namedResults))
			for _, nr := range b.namedResults {
				namedSet[nr] = true
			}
			if b.localHoldsBorrow(p.Base) {
				b.escapedBorrows = append(b.escapedBorrows, p.Base)
			}
			mustDropBases := make(map[LocalID]bool, len(ce.mustDrops))
			for _, dp := range ce.mustDrops {
				mustDropBases[dp.Base] = true
			}
			var de deferredEffect
			de.pos = s.Pos()
			seenEsc := make(map[LocalID]bool)
			for _, wp := range ce.writes {
				if !mustDropBases[wp.Base] && !namedSet[wp.Base] {
					de.writes = append(de.writes, wp)
					if !seenEsc[wp.Base] && b.fn.Locals[wp.Base].Kind == KindOwned {
						seenEsc[wp.Base] = true
					}
				}
			}
			for _, rp := range ce.reads {
				if !mustDropBases[rp.Base] && !namedSet[rp.Base] {
					de.reads = append(de.reads, rp)
					if !seenEsc[rp.Base] && b.fn.Locals[rp.Base].Kind == KindOwned {
						seenEsc[rp.Base] = true
					}
				}
			}
			if len(de.writes) > 0 || len(de.reads) > 0 {
				b.deferredEffects = append(b.deferredEffects, de)
			}
			if len(ce.namedAssigns) > 0 {
				b.deferredNamedAssigns = append(b.deferredNamedAssigns, ce.namedAssigns...)
			}
			prevDefer := b.inDeferCall
			b.inDeferCall = true
			for _, arg := range s.Call.Args {
				if ap, ok := b.placeOf(arg); ok && b.localHoldsBorrow(ap.Base) {
					b.escapedBorrows = append(b.escapedBorrows, ap.Base)
				}
				b.lowerValueArg(arg, "defer closure()")
			}
			b.inDeferCall = prevDefer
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
						// P101: In Go, `defer x.Drop()` on a value struct with a pointer
						// receiver evaluates `&x` (capturing x's slot by reference), unlike
						// `defer f.Close()` on pointer-typed `*os.File` which copies the pointer.
						byRef := false
						if fnObj, ok := sel.Obj().(*types.Func); ok {
							if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
								if _, isPtrRecv := types.Unalias(msig.Recv().Type()).(*types.Pointer); isPtrRecv {
									if xt := b.info.TypeOf(selExpr.X); xt != nil {
										if _, isValPtr := types.Unalias(xt).(*types.Pointer); !isValPtr {
											byRef = true
										}
									}
								}
							}
						}
						b.emit(&StmtDrop{
							Place:        recvPlace,
							Explicit:     true,
							Deferred:     true,
							ByRefCapture: byRef,
							Reason:       "defer " + methodName + "()",
							Pos:          s.Pos(),
						})
						return
					}
				}
			} else if sel.Kind() == types.MethodExpr && len(s.Call.Args) >= 1 {
				if recvPlace, hasRecv := b.argPlaceUnwrappingAddr(s.Call.Args[0]); hasRecv {
					methodName := selExpr.Sel.Name
					if b.isDropMethod(recvPlace.Base, sel.Recv(), sel, methodName) {
						byRef := false
						if un, ok := unwrapParens(s.Call.Args[0]).(*ast.UnaryExpr); ok && un.Op == token.AND {
							byRef = true
						}
						b.emit(&StmtDrop{
							Place:        recvPlace,
							Explicit:     true,
							Deferred:     true,
							ByRefCapture: byRef,
							Reason:       "defer " + methodName + "()",
							Pos:          s.Pos(),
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
		prevDefer := b.inDeferCall
		b.inDeferCall = true
		for i, arg := range s.Call.Args {
			if deferredParamArgs[i] {
				continue
			}
			if ap, ok := b.placeOf(arg); ok && b.localHoldsBorrow(ap.Base) {
				b.escapedBorrows = append(b.escapedBorrows, ap.Base)
			}
			b.lowerValueArg(arg, "defer func()")
		}
		b.inDeferCall = prevDefer
		// P55 / P141 / P165_b: Record assignments to outer named result variables
		// (including struct fields like `res.R = x.Borrow()`) inside a deferred
		// closure so `lowerReturnStmt` replays them at return. Track locals
		// participating in those assignments so we do not falsely keep moved
		// locals live past the replayed assignment or double-drop them.
		namedSet := make(map[LocalID]bool, len(b.namedResults))
		for _, nr := range b.namedResults {
			namedSet[nr] = true
		}
		namedAssignStmts := make(map[*ast.AssignStmt]bool)
		namedAssignVars := make(map[LocalID]bool)
		if len(b.namedResults) > 0 {
			ast.Inspect(fl.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok || as.Tok != token.ASSIGN {
					return true
				}
				for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
					if lp, ok := b.placeOf(as.Lhs[i]); ok && namedSet[lp.Base] {
						namedAssignStmts[as] = true
						namedAssignVars[lp.Base] = true
						ast.Inspect(as.Rhs[i], func(rn ast.Node) bool {
							if ident, ok := rn.(*ast.Ident); ok && ident.Name != "_" {
								if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
									if rid, exists := b.vars[v]; exists {
										if b.fn.Locals[rid].Kind == KindOwned {
											namedAssignVars[rid] = true
										}
									}
								}
							}
							return true
						})
						b.deferredNamedAssigns = append(b.deferredNamedAssigns, deferredNamedAssign{
							target: lp,
							rhs:    as.Rhs[i],
							pos:    as.Pos(),
						})
					}
				}
				return true
			})
		}
		prevClosures := len(b.closures)
		b.buildClosureFuncWithCallArgs(fl, s.Call.Args)
		var summary closureEffectSummary
		if len(b.closures) > prevClosures {
			summary = b.summarizeClosure(fl, b.closures[prevClosures])
		}
		candidates := make(map[LocalID]bool)
		var de deferredEffect
		de.pos = s.Pos()
		seenRead := make(map[string]bool)
		seenWrite := make(map[string]bool)
		addRead := func(p Place) {
			k := p.Key()
			if !seenRead[k] {
				seenRead[k] = true
				de.reads = append(de.reads, p)
			}
		}
		addWrite := func(p Place) {
			k := p.Key()
			if !seenWrite[k] {
				seenWrite[k] = true
				de.writes = append(de.writes, p)
			}
		}
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && namedAssignStmts[as] {
				return false
			}
			if id, ok := b.dropCallLocal(n); ok {
				candidates[id] = true
			}
			// P19: Any borrow (or borrow-holding local) captured by a deferred
			// closure stays live until function exit, when the defer runs.
			if ident, ok := n.(*ast.Ident); ok && ident.Name != "_" {
				if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
					if id, exists := b.vars[v]; exists && !namedSet[id] {
						if b.localHoldsBorrow(id) {
							addRead(LocalPlace(id))
						}
					}
				}
			}
			return true
		})
		for id := range candidates {
			drops, _ := b.stmtsAlwaysDrop(fl.Body.List, id)
			// P101: Record conditional deferred drops too (`Conditional: !drops`)
			// so a subsequent explicit `x.Drop()` triggers E002 without falsely
			// satisfying MustDrop on exit paths where the condition was false.
			b.emit(&StmtDrop{
				Place:        LocalPlace(id),
				Explicit:     true,
				Deferred:     true,
				ByRefCapture: true,
				Conditional:  !drops,
				Reason:       "defer func()",
				Pos:          s.Pos(),
			})
		}
		// P141: Also record deferred drops/consumes from helper calls inside the
		// deferred closure (e.g. `defer func() { consumeOwn(x) }()`), skipping
		// locals already handled by `candidates` or `namedAssignVars`.
		droppedBySummary := make(map[LocalID]bool)
		for _, dp := range summary.mustDrops {
			if candidates[dp.Base] || namedAssignVars[dp.Base] {
				continue
			}
			droppedBySummary[dp.Base] = true
			b.emit(&StmtDrop{
				Place:        dp,
				Explicit:     true,
				Deferred:     true,
				ByRefCapture: true,
				Conditional:  false,
				Reason:       "defer func()",
				Pos:          s.Pos(),
			})
		}
		for _, dp := range summary.mayDrops {
			if candidates[dp.Base] || droppedBySummary[dp.Base] || namedAssignVars[dp.Base] {
				continue
			}
			droppedBySummary[dp.Base] = true
			b.emit(&StmtDrop{
				Place:        dp,
				Explicit:     true,
				Deferred:     true,
				ByRefCapture: true,
				Conditional:  true,
				Reason:       "defer func()",
				Pos:          s.Pos(),
			})
		}
		// P141: Record closure writes and reads into LIFO deferredEffects so
		// `defer func() { seen = r.Deref() }()` followed by `defer func() { x.Set(99) }()`
		// replays `x.Set(99)` before `r.Deref()` at function exit.
		for _, wp := range summary.writes {
			if !namedSet[wp.Base] && !namedAssignVars[wp.Base] && !candidates[wp.Base] && !droppedBySummary[wp.Base] {
				addWrite(wp)
			}
		}
		for _, rp := range summary.reads {
			if !namedSet[rp.Base] && !namedAssignVars[rp.Base] && !candidates[rp.Base] && !droppedBySummary[rp.Base] {
				addRead(rp)
			}
		}
		// Also keep captured KindOwned locals that are read/used (not dropped)
		// by the deferred closure alive until exit so dropping them before
		// return triggers E001 (ev_p19_defer_drop).
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && namedAssignStmts[as] {
				return false
			}
			if ident, ok := n.(*ast.Ident); ok && ident.Name != "_" {
				if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
					if id, exists := b.vars[v]; exists && !candidates[id] && !droppedBySummary[id] && !namedSet[id] && !namedAssignVars[id] {
						if b.fn.Locals[id].Kind == KindOwned {
							addRead(LocalPlace(id))
						}
					}
				}
			}
			return true
		})
		if len(de.writes) > 0 || len(de.reads) > 0 {
			b.deferredEffects = append(b.deferredEffects, de)
		}
		return
	}
	// P20 / P55 / P74: General `defer call(args...)` evaluates arguments (and
	// receiver) at the defer statement, but the call runs at function exit, so
	// borrows and owned receivers stay live until function exit.
	// Skip adding bare KindMut args directly here because lowerUserCall creates
	// a call-scoped reborrow temp added to escapedBorrows (avoids P74 self-conflict).
	if selExpr, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
		if rp, ok := b.placeOf(selExpr.X); ok {
			if b.localHoldsBorrow(rp.Base) || b.fn.Locals[rp.Base].Kind == KindOwned {
				b.escapedBorrows = append(b.escapedBorrows, rp.Base)
			}
		}
	} else if fp, ok := b.placeOf(s.Call.Fun); ok && b.localHoldsBorrow(fp.Base) {
		b.escapedBorrows = append(b.escapedBorrows, fp.Base)
	}
	for _, arg := range s.Call.Args {
		if ap, ok := b.placeOf(arg); ok && b.localHoldsBorrow(ap.Base) && b.fn.Locals[ap.Base].Kind != KindMut {
			b.escapedBorrows = append(b.escapedBorrows, ap.Base)
		}
	}
	prevDefer := b.inDeferCall
	b.inDeferCall = true
	b.lowerCall(s.Call, nil)
	b.inDeferCall = prevDefer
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
	if (loc.MustDrop || loc.Kind == KindOwned) && b.isDropMethod(recvPlace.Base, sel.Recv(), sel, selExpr.Sel.Name) {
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
		if typeName, _, isOwn := resolveOwnMethodSelection(sel); isOwn && typeName == "Own" {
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
	b.emitGenericStaticForExpr(s.Call, "go", s.Pos())
	seen := make(map[string]bool)
	var captured []Place
	recordCap := func(p Place) {
		k := p.Key()
		if !seen[k] {
			seen[k] = true
			captured = append(captured, p)
		}
	}

	_, isFuncLitGo := unwrapParens(s.Call.Fun).(*ast.FuncLit)
	inspectNodeForCaps := func(root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			// P83: For direct `go consume(p.A)` (non-FuncLit), preserve field projections
			// on selector expressions so moving `p.A` does not conflict with sibling `p.B`.
			if !isFuncLitGo {
				if selExpr, ok := n.(*ast.SelectorExpr); ok {
					if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.FieldVal {
						if p, ok := b.placeOf(selExpr); ok && len(p.Projections) > 0 {
							recordCap(p)
							return false
						}
					}
				}
			}
			ident, ok := n.(*ast.Ident)
			if !ok || ident.Name == "_" {
				return true
			}
			obj := b.info.ObjectOf(ident)
			v, ok := obj.(*types.Var)
			if !ok {
				return true
			}
			if id, exists := b.vars[v]; exists {
				lp := LocalPlace(id)
				if !seen[lp.Key()] {
					recordCap(lp)
					if ce, hasCE := b.closureEffects[id]; hasCE {
						allCE := make([]Place, 0, len(ce.mustDrops)+len(ce.mayDrops)+len(ce.writes)+len(ce.reads))
						allCE = append(allCE, ce.mustDrops...)
						allCE = append(allCE, ce.mayDrops...)
						allCE = append(allCE, ce.writes...)
						allCE = append(allCE, ce.reads...)
						for _, cp := range allCE {
							recordCap(cp)
						}
					}
					if mvs, hasMV := b.methodVals[id]; hasMV {
						for _, mv := range mvs {
							recordCap(mv.recvPlace)
						}
					}
				}
			}
			return true
		})
	}
	if isFuncLitGo {
		inspectNodeForCaps(s.Call)
	} else {
		// P158: For direct `go fn(args...)`, arguments are evaluated synchronously
		// in the caller goroutine before spawning. Purely copyable scalar args
		// (e.g. `go notify(g.Deref())` or `go notify(p.Val)`) are copied by value
		// and do not capture `g` or move `p.Val`.
		inspectNodeForCaps(s.Call.Fun)
		for _, arg := range s.Call.Args {
			argType := b.info.TypeOf(arg)
			argKind, _, _ := b.classifyTypeForBuilder(argType)
			if argKind == KindCopy && !ContainsRefType(argType) {
				b.lowerExpr(arg)
				continue
			}
			inspectNodeForCaps(arg)
		}
	}

	// P35/P36: Validate call arguments on `go f(args...)`:
	// - Unwrap inline boxed borrows (`go sink(any(x.BorrowMut()))`) into `captured`.
	// - Detect duplicate moves of the same owned/mut place in the same `go` call
	//   (`go consumeBoth(x, x, out)` or `go f(Pair{A: x, B: x})`) without
	//   double-moving valid single-use `go consume(x)` calls.
	type goArgMove struct {
		place Place
		pos   token.Pos
	}
	var seenGoMoves []goArgMove
	var collectGoArgMoves func(expr ast.Expr)
	collectGoArgMoves = func(expr ast.Expr) {
		u := unwrapParens(expr)
		if p, ok := b.placeOf(u); ok {
			effKind := b.fn.Locals[p.Base].Kind
			if len(p.Projections) > 0 {
				effKind, _, _ = b.classifyTypeForBuilder(b.info.TypeOf(u))
			}
			if effKind == KindOwned || effKind == KindMut {
				for _, prev := range seenGoMoves {
					if PlacesConflict(prev.place, p) {
						b.emit(&StmtMove{Place: prev.place, Reason: "go call", Pos: prev.pos})
						b.emit(&StmtMove{Place: p, Reason: "go call", Pos: u.Pos()})
						return
					}
				}
				seenGoMoves = append(seenGoMoves, goArgMove{place: p, pos: u.Pos()})
			}
			return
		}
		if cl, ok := u.(*ast.CompositeLit); ok {
			for _, elt := range cl.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					collectGoArgMoves(kv.Value)
				} else {
					collectGoArgMoves(elt)
				}
			}
		}
	}
	for _, arg := range s.Call.Args {
		if p, _, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
			recordCap(p)
		}
		collectGoArgMoves(arg)
	}

	var mutated []Place
	seenMut := make(map[LocalID]bool)
	recordMutated := func(id LocalID, forceValueStruct bool) {
		if seenMut[id] || int(id) < 0 || int(id) >= len(b.fn.Locals) {
			return
		}
		loc := b.fn.Locals[id]
		if loc.Kind == KindCopy && !isSyncOrReadOnlyStdType(loc.Type) && (forceValueStruct || typeContainsMutableRef(loc.Type)) {
			seenMut[id] = true
			mutated = append(mutated, LocalPlace(id))
		}
	}

	// P37: Track owned variables captured BY REFERENCE inside `go func() { ... }()`
	// (distinct from by-value arguments in `s.Call.Args`). In Go, reassigning
	// a variable captured by reference (`x = own.New(42)`) mutates the same
	// heap slot the goroutine concurrently accesses.
	var byRefCaptured []Place
	if fl, ok := unwrapParens(s.Call.Fun).(*ast.FuncLit); ok {
		prevClosures := len(b.closures)
		b.buildClosureFuncDetached(fl)
		if len(b.closures) > prevClosures {
			summary := b.summarizeClosure(fl, b.closures[prevClosures])
			for _, wp := range summary.writes {
				recordMutated(wp.Base, false)
			}
		}
		if fl.Body != nil {
			seenByRef := make(map[LocalID]bool)
			ast.Inspect(fl.Body, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if !ok || ident.Name == "_" {
					return true
				}
				if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
					if id, exists := b.vars[v]; exists && !seenByRef[id] {
						if b.fn.Locals[id].Kind == KindOwned {
							seenByRef[id] = true
							byRefCaptured = append(byRefCaptured, LocalPlace(id))
						}
					}
				}
				return true
			})
		}
	} else {
		if selExpr, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
			// Direct `go c.Inc()` on an unannotated pointer-receiver method of a raw pointer or value struct (P143).
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
				if recvPlace, hasRecv := b.placeOf(selExpr.X); hasRecv {
					if fnObj, ok := sel.Obj().(*types.Func); ok {
						if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
							if _, isPtr := types.Unalias(msig.Recv().Type()).(*types.Pointer); isPtr {
								if _, hasSpec := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); !hasSpec {
									recordMutated(recvPlace.Base, true)
								}
							}
						}
					}
				}
			}
		} else if p, ok := b.placeOf(s.Call.Fun); ok && len(p.Projections) == 0 {
			if ce, hasCE := b.closureEffects[p.Base]; hasCE {
				for _, wp := range ce.writes {
					recordMutated(wp.Base, false)
				}
			}
			// P143: Bound pointer-receiver method value (`f := c.Inc; go f()`).
			if mvs, hasMV := b.methodVals[p.Base]; hasMV {
				for _, mv := range mvs {
					if mv.sel != nil {
						if fnObj, ok := mv.sel.Obj().(*types.Func); ok {
							if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
								if _, isPtr := types.Unalias(msig.Recv().Type()).(*types.Pointer); isPtr {
									if _, hasSpec := b.lookupMethodSpec(mv.recvType, mv.sel, mv.methodName); !hasSpec {
										recordMutated(mv.recvPlace.Base, true)
									}
								}
							}
						}
					}
				}
			}
		}
		// P143: Direct `go f(s)` passing a mutable ref (slice/map/*T) to an
		// unannotated function/method or a schema `mut` parameter can mutate `s`
		// concurrently with subsequent uses in the parent goroutine.
		var callSig *types.Signature
		if ft := b.info.TypeOf(s.Call.Fun); ft != nil {
			callSig, _ = types.Unalias(ft).Underlying().(*types.Signature)
		}
		var calleeSpec *schema.FuncSpec
		hasCalleeSpec := false
		if selExpr, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
				if ms, okM := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); okM {
					calleeSpec = &schema.FuncSpec{Params: ms.Params}
					hasCalleeSpec = true
				}
			}
		}
		if !hasCalleeSpec {
			if fnObj, _ := b.calleeFunc(s.Call.Fun); fnObj != nil && fnObj.Pkg() != nil {
				if fs, okF := b.reg.LookupFunc(fnObj.Pkg().Path(), fnObj.Name()); okF {
					fsCopy := fs
					calleeSpec = &fsCopy
					hasCalleeSpec = true
				}
			}
		}
		for i, arg := range s.Call.Args {
			if hasCalleeSpec {
				if paramSpecAt(calleeSpec.Params, i).Mode != schema.ModeMut {
					continue
				}
				if ap, ok := b.placeOf(arg); ok {
					recordMutated(ap.Base, false)
				}
				continue
			}
			var paramType types.Type
			if callSig != nil && callSig.Params().Len() > 0 {
				if callSig.Variadic() && !s.Call.Ellipsis.IsValid() && i >= callSig.Params().Len()-1 {
					if sl, ok := callSig.Params().At(callSig.Params().Len() - 1).Type().(*types.Slice); ok {
						paramType = sl.Elem()
					}
				} else if i < callSig.Params().Len() {
					paramType = callSig.Params().At(i).Type()
				}
			}
			if paramType != nil && isMutableRefType(paramType) && !isSyncOrReadOnlyStdType(paramType) {
				if ap, ok := b.placeOf(arg); ok {
					recordMutated(ap.Base, false)
				}
			}
		}
	}

	b.emit(&StmtSpawn{
		Captured:      captured,
		ByRefCaptured: byRefCaptured,
		Mutated:       mutated,
		Pos:           s.Pos(),
	})
	if b.scopedParam >= 0 {
		// P158: Inline goroutine closures (`go func() { ... }()`) run concurrently
		// after unlock so any mention of a scoped alias escapes; direct calls
		// (`go notify(g.Deref())` / `go notify(p.Val)`) only escape if the callee
		// or an argument actually carries a scoped reference (not a copied scalar).
		scopedEscapes := false
		if _, isLit := unwrapParens(s.Call.Fun).(*ast.FuncLit); isLit {
			scopedEscapes = b.exprMentionsScopedAlias(s.Call.Fun)
		} else {
			scopedEscapes = b.exprCarriesScopedRef(s.Call.Fun)
		}
		if !scopedEscapes {
			for _, arg := range s.Call.Args {
				if b.exprCarriesScopedRef(arg) {
					scopedEscapes = true
					break
				}
			}
		}
		if scopedEscapes {
			b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: s.Pos()})
		}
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

func typeContainsMutableRef(t types.Type) bool {
	return typeContainsMutableRefVisited(t, make(map[types.Type]bool))
}

func typeContainsMutableRefVisited(t types.Type, visited map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if isMutableRefType(t) {
		return true
	}
	if visited[t] {
		return false
	}
	visited[t] = true
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if typeContainsMutableRefVisited(u.Field(i).Type(), visited) {
				return true
			}
		}
	case *types.Array:
		return typeContainsMutableRefVisited(u.Elem(), visited)
	}
	return false
}

func isSyncOrReadOnlyStdType(t types.Type) bool {
	if t == nil {
		return false
	}
	pkgPath, _, _ := namedTypeInfo(t)
	switch pkgPath {
	case "sync", "sync/atomic", "context", "testing":
		return true
	}
	return isOwnPkgPath(pkgPath)
}

func mergeEscapedBorrows(base, extra []LocalID) []LocalID {
	seen := make(map[LocalID]bool, len(base))
	out := append([]LocalID(nil), base...)
	for _, id := range base {
		seen[id] = true
	}
	for _, id := range extra {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

type builderBranchState struct {
	closureEffects       map[LocalID]closureEffectSummary
	methodVals           map[LocalID][]boundMethodVal
	methodExprs          map[LocalID][]boundMethodExpr
	mutexAliases         map[lockKey]lockKey
	readOnlyAliases      map[LocalID]bool
	readOnlyPlaces       map[string]bool
	scopedAliases        map[LocalID]bool
	escapedBorrows       []LocalID
	deferredEffects      []deferredEffect
	deferredNamedAssigns []deferredNamedAssign
}

func (b *builder) snapshotBranchState() builderBranchState {
	st := builderBranchState{
		closureEffects:       make(map[LocalID]closureEffectSummary, len(b.closureEffects)),
		methodVals:           make(map[LocalID][]boundMethodVal, len(b.methodVals)),
		methodExprs:          make(map[LocalID][]boundMethodExpr, len(b.methodExprs)),
		mutexAliases:         make(map[lockKey]lockKey, len(b.mutexAliases)),
		readOnlyAliases:      make(map[LocalID]bool, len(b.readOnlyAliases)),
		readOnlyPlaces:       make(map[string]bool, len(b.readOnlyPlaces)),
		scopedAliases:        make(map[LocalID]bool, len(b.scopedAliases)),
		escapedBorrows:       append([]LocalID(nil), b.escapedBorrows...),
		deferredEffects:      append([]deferredEffect(nil), b.deferredEffects...),
		deferredNamedAssigns: append([]deferredNamedAssign(nil), b.deferredNamedAssigns...),
	}
	for k, v := range b.closureEffects {
		st.closureEffects[k] = v
	}
	for k, v := range b.methodVals {
		st.methodVals[k] = append([]boundMethodVal(nil), v...)
	}
	for k, v := range b.methodExprs {
		st.methodExprs[k] = append([]boundMethodExpr(nil), v...)
	}
	for k, v := range b.mutexAliases {
		st.mutexAliases[k] = v
	}
	for k, v := range b.readOnlyAliases {
		st.readOnlyAliases[k] = v
	}
	for k, v := range b.readOnlyPlaces {
		st.readOnlyPlaces[k] = v
	}
	for k, v := range b.scopedAliases {
		st.scopedAliases[k] = v
	}
	return st
}

func (b *builder) restoreBranchState(st builderBranchState) {
	b.closureEffects = make(map[LocalID]closureEffectSummary, len(st.closureEffects))
	for k, v := range st.closureEffects {
		b.closureEffects[k] = v
	}
	b.methodVals = make(map[LocalID][]boundMethodVal, len(st.methodVals))
	for k, v := range st.methodVals {
		b.methodVals[k] = append([]boundMethodVal(nil), v...)
	}
	b.methodExprs = make(map[LocalID][]boundMethodExpr, len(st.methodExprs))
	for k, v := range st.methodExprs {
		b.methodExprs[k] = append([]boundMethodExpr(nil), v...)
	}
	b.mutexAliases = make(map[lockKey]lockKey, len(st.mutexAliases))
	for k, v := range st.mutexAliases {
		b.mutexAliases[k] = v
	}
	b.readOnlyAliases = make(map[LocalID]bool, len(st.readOnlyAliases))
	for k, v := range st.readOnlyAliases {
		b.readOnlyAliases[k] = v
	}
	if len(st.readOnlyPlaces) > 0 {
		b.readOnlyPlaces = make(map[string]bool, len(st.readOnlyPlaces))
		for k, v := range st.readOnlyPlaces {
			b.readOnlyPlaces[k] = v
		}
	} else {
		b.readOnlyPlaces = nil
	}
	b.scopedAliases = make(map[LocalID]bool, len(st.scopedAliases))
	for k, v := range st.scopedAliases {
		b.scopedAliases[k] = v
	}
	b.escapedBorrows = append([]LocalID(nil), st.escapedBorrows...)
	b.deferredEffects = append([]deferredEffect(nil), st.deferredEffects...)
	b.deferredNamedAssigns = append([]deferredNamedAssign(nil), st.deferredNamedAssigns...)
}

func mergeMethodValSlices(a, b []boundMethodVal) []boundMethodVal {
	out := append([]boundMethodVal(nil), a...)
	for _, mv := range b {
		dup := false
		for _, cur := range out {
			if cur.recvPlace.Key() == mv.recvPlace.Key() && cur.methodName == mv.methodName && cur.ownType == mv.ownType {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, mv)
		}
	}
	return out
}

func mergeMethodExprSlices(a, b []boundMethodExpr) []boundMethodExpr {
	out := append([]boundMethodExpr(nil), a...)
	for _, me := range b {
		dup := false
		for _, cur := range out {
			if cur.typeName == me.typeName && cur.methodName == me.methodName && cur.isOwn == me.isOwn {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, me)
		}
	}
	return out
}

func mergeBranchStates(a, b builderBranchState) builderBranchState {
	out := builderBranchState{
		closureEffects:       make(map[LocalID]closureEffectSummary, len(a.closureEffects)+len(b.closureEffects)),
		methodVals:           make(map[LocalID][]boundMethodVal, len(a.methodVals)+len(b.methodVals)),
		methodExprs:          make(map[LocalID][]boundMethodExpr, len(a.methodExprs)+len(b.methodExprs)),
		mutexAliases:         make(map[lockKey]lockKey, len(a.mutexAliases)+len(b.mutexAliases)),
		readOnlyAliases:      make(map[LocalID]bool, len(a.readOnlyAliases)+len(b.readOnlyAliases)),
		readOnlyPlaces:       make(map[string]bool, len(a.readOnlyPlaces)+len(b.readOnlyPlaces)),
		scopedAliases:        make(map[LocalID]bool, len(a.scopedAliases)+len(b.scopedAliases)),
		escapedBorrows:       mergeEscapedBorrows(a.escapedBorrows, b.escapedBorrows),
		deferredEffects:      mergeDeferredEffects(a.deferredEffects, b.deferredEffects),
		deferredNamedAssigns: mergeDeferredNamedAssigns(a.deferredNamedAssigns, b.deferredNamedAssigns),
	}
	allCE := make(map[LocalID]bool, len(a.closureEffects)+len(b.closureEffects))
	for k := range a.closureEffects {
		allCE[k] = true
	}
	for k := range b.closureEffects {
		allCE[k] = true
	}
	for k := range allCE {
		va, oka := a.closureEffects[k]
		vb, okb := b.closureEffects[k]
		if oka && okb {
			out.closureEffects[k] = mergeClosureSummaries(va, vb)
		} else if oka {
			out.closureEffects[k] = mergeClosureSummaries(va, closureEffectSummary{})
		} else {
			out.closureEffects[k] = mergeClosureSummaries(closureEffectSummary{}, vb)
		}
	}
	for k, v := range a.methodVals {
		out.methodVals[k] = mergeMethodValSlices(v, b.methodVals[k])
	}
	for k, v := range b.methodVals {
		if _, ok := out.methodVals[k]; !ok {
			out.methodVals[k] = append([]boundMethodVal(nil), v...)
		}
	}
	for k, v := range a.methodExprs {
		out.methodExprs[k] = mergeMethodExprSlices(v, b.methodExprs[k])
	}
	for k, v := range b.methodExprs {
		if _, ok := out.methodExprs[k]; !ok {
			out.methodExprs[k] = append([]boundMethodExpr(nil), v...)
		}
	}
	for k, v := range a.mutexAliases {
		out.mutexAliases[k] = v
	}
	for k, v := range b.mutexAliases {
		if _, ok := out.mutexAliases[k]; !ok {
			out.mutexAliases[k] = v
		}
	}
	for k, v := range a.readOnlyAliases {
		if v {
			out.readOnlyAliases[k] = true
		}
	}
	for k, v := range b.readOnlyAliases {
		if v {
			out.readOnlyAliases[k] = true
		}
	}
	for k, v := range a.readOnlyPlaces {
		if v {
			out.readOnlyPlaces[k] = true
		}
	}
	for k, v := range b.readOnlyPlaces {
		if v {
			out.readOnlyPlaces[k] = true
		}
	}
	for k, v := range a.scopedAliases {
		if v {
			out.scopedAliases[k] = true
		}
	}
	for k, v := range b.scopedAliases {
		if v {
			out.scopedAliases[k] = true
		}
	}
	return out
}

func (b *builder) prescanGotoFuncAssigns(body *ast.BlockStmt) {
	if body == nil || b.info == nil {
		return
	}
	hasGoto := false
	ast.Inspect(body, func(n ast.Node) bool {
		if br, ok := n.(*ast.BranchStmt); ok && br.Tok == token.GOTO {
			hasGoto = true
			return false
		}
		return true
	})
	if !hasGoto {
		return
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isFL := n.(*ast.FuncLit); isFL {
			return false
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok || (as.Tok != token.ASSIGN && as.Tok != token.DEFINE) {
			return true
		}
		for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
			id, ok := unwrapParens(as.Lhs[i]).(*ast.Ident)
			if !ok || id.Name == "_" {
				continue
			}
			v, ok := b.info.ObjectOf(id).(*types.Var)
			if !ok {
				continue
			}
			rhs := unwrapParens(as.Rhs[i])
			if fl, ok := rhs.(*ast.FuncLit); ok && fl.Body != nil {
				if b.preScannedClosures == nil {
					b.preScannedClosures = make(map[*types.Var]*ast.FuncLit)
				}
				b.preScannedClosures[v] = fl
			} else if selExpr, ok := rhs.(*ast.SelectorExpr); ok {
				if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
					if b.preScannedMethodVals == nil {
						b.preScannedMethodVals = make(map[*types.Var]*ast.SelectorExpr)
					}
					b.preScannedMethodVals[v] = selExpr
				}
			}
		}
		return true
	})
}

// matchCommaOkTypeAssert checks if `if a, ok := i.(T); ok` (or `!ok`) is a
// comma-ok type assertion whose move of `i` should occur only on the `ok == true`
// branch (P87).
func (b *builder) matchCommaOkTypeAssert(initStmt ast.Stmt, cond ast.Expr) (srcPlace Place, lhs0 Place, okOnThen bool, pos token.Pos, matched bool) {
	as, ok := initStmt.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != 2 || len(as.Rhs) != 1 {
		return Place{}, Place{}, false, token.NoPos, false
	}
	ta, ok := unwrapParens(as.Rhs[0]).(*ast.TypeAssertExpr)
	if !ok {
		return Place{}, Place{}, false, token.NoPos, false
	}
	okIdent, ok := unwrapParens(as.Lhs[1]).(*ast.Ident)
	if !ok || okIdent.Name == "_" {
		return Place{}, Place{}, false, token.NoPos, false
	}
	okObj := b.info.Defs[okIdent]
	if okObj == nil {
		okObj = b.info.ObjectOf(okIdent)
	}
	if okObj == nil {
		return Place{}, Place{}, false, token.NoPos, false
	}
	uCond := unwrapParens(cond)
	if id, isId := uCond.(*ast.Ident); isId && b.info.ObjectOf(id) == okObj {
		okOnThen = true
	} else if un, isUn := uCond.(*ast.UnaryExpr); isUn && un.Op == token.NOT {
		if id, isId := unwrapParens(un.X).(*ast.Ident); isId && b.info.ObjectOf(id) == okObj {
			okOnThen = false
		} else {
			return Place{}, Place{}, false, token.NoPos, false
		}
	} else {
		return Place{}, Place{}, false, token.NoPos, false
	}
	// Register declared LHS variables without moving ta.X yet.
	if as.Tok == token.DEFINE {
		for _, lhs := range as.Lhs {
			if ident, isId := lhs.(*ast.Ident); isId && ident.Name != "_" {
				if v, isVar := b.info.Defs[ident].(*types.Var); isVar {
					b.ensureVar(v, ident.Pos(), false)
				}
			}
		}
	}
	sp, hasSrc := b.resolveOrMaterializePlace(ta.X)
	if !hasSrc {
		return Place{}, Place{}, false, token.NoPos, false
	}
	b.emit(&StmtRead{Place: sp, Pos: ta.Pos()})
	if p1, ok1 := b.placeOf(as.Lhs[1]); ok1 {
		b.emit(&StmtInit{Target: p1, Pos: as.Pos()})
	}
	lp0, hasLhs0 := b.placeOf(as.Lhs[0])
	if !hasLhs0 {
		return Place{}, Place{}, false, token.NoPos, false
	}
	b.emit(&StmtInit{Target: lp0, Pos: as.Pos()})
	return sp, lp0, okOnThen, ta.Pos(), true
}

func (b *builder) lowerIfStmt(s *ast.IfStmt) {
	taSrc, taLhs0, taOnThen, taPos, isCommaOkTA := b.matchCommaOkTypeAssert(s.Init, s.Cond)
	if !isCommaOkTA && s.Init != nil {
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

	// P75 / P126 / P155: Snapshot branch-sensitive builder state before branching
	// so early-return branches do not leak closure/methodVal/methodExpr/mutexAlias/
	// readOnly/escapedBorrows updates onto non-taken paths, and joining branches
	// accurately merge effects.
	savedState := b.snapshotBranchState()
	hasMerged := false
	var mergedState builderBranchState
	mergeCurrent := func() {
		cur := b.snapshotBranchState()
		if !hasMerged {
			mergedState = cur
			hasMerged = true
		} else {
			mergedState = mergeBranchStates(mergedState, cur)
		}
	}

	if s.Else != nil {
		elseBB := b.fn.NewBlock("if.else")
		b.terminate(&TermBranch{True: thenBB, False: elseBB})

		b.branchDepth++
		b.cur = thenBB
		b.restoreBranchState(savedState)
		if isCommaOkTA && taOnThen {
			b.assignTypeAssertInto(taSrc, &taLhs0, taPos)
		}
		if errOnThen {
			for _, resID := range guarded {
				b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
			}
		}
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			mergeCurrent()
			b.terminate(&TermGoto{Target: afterBB})
		}

		b.cur = elseBB
		b.restoreBranchState(savedState)
		if isCommaOkTA && !taOnThen {
			b.assignTypeAssertInto(taSrc, &taLhs0, taPos)
		}
		if len(guarded) > 0 && !errOnThen {
			for _, resID := range guarded {
				b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
			}
		}
		b.lowerStmt(s.Else, "")
		if !b.isTerminated() {
			mergeCurrent()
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
		b.restoreBranchState(savedState)
		if isCommaOkTA && taOnThen {
			b.assignTypeAssertInto(taSrc, &taLhs0, taPos)
		}
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			mergeCurrent()
			b.terminate(&TermGoto{Target: afterBB})
		}

		b.cur = elseBB
		b.restoreBranchState(savedState)
		for _, resID := range guarded {
			b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
		}
		mergeCurrent()
		b.terminate(&TermGoto{Target: afterBB})
		b.branchDepth--
	} else if isCommaOkTA && !taOnThen {
		elseBB := b.fn.NewBlock("if.else.ta")
		b.terminate(&TermBranch{True: thenBB, False: elseBB})

		b.branchDepth++
		b.cur = thenBB
		b.restoreBranchState(savedState)
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			mergeCurrent()
			b.terminate(&TermGoto{Target: afterBB})
		}

		b.cur = elseBB
		b.restoreBranchState(savedState)
		b.assignTypeAssertInto(taSrc, &taLhs0, taPos)
		mergeCurrent()
		b.terminate(&TermGoto{Target: afterBB})
		b.branchDepth--
	} else {
		b.terminate(&TermBranch{True: thenBB, False: afterBB})
		// Implicit false branch preserves savedState onto afterBB.
		mergedState = savedState
		hasMerged = true

		b.branchDepth++
		b.cur = thenBB
		b.restoreBranchState(savedState)
		if isCommaOkTA && taOnThen {
			b.assignTypeAssertInto(taSrc, &taLhs0, taPos)
		}
		if errOnThen {
			for _, resID := range guarded {
				b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
			}
		}
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			mergeCurrent()
			b.terminate(&TermGoto{Target: afterBB})
		}
		b.branchDepth--
	}

	if hasMerged {
		b.restoreBranchState(mergedState)
	} else {
		b.restoreBranchState(savedState)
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

	bodyLocalStart := len(b.fn.Locals)
	b.targets = append(b.targets, branchTarget{
		label:          label,
		breakBB:        exitBB,
		continueBB:     continueBB,
		bodyLocalStart: bodyLocalStart,
	})

	savedLoopState := b.snapshotBranchState()
	b.cur = bodyBB
	b.lowerBlockStmt(s.Body)
	bodyFellThrough := !b.isTerminated()
	if bodyFellThrough {
		// P76 / P140: Emit StmtStorageDead for locals declared inside the loop body
		// so each iteration gets a fresh storage cell (clearing spawnedByRef),
		// EXCEPT locals kept alive by a defer registered inside the loop body.
		endPos := s.Body.Rbrace
		for i := bodyLocalStart; i < len(b.fn.Locals); i++ {
			loc := b.fn.Locals[i]
			if !loc.IsTemp && !loc.IsParam && !b.isEscapedBorrow(loc.ID) {
				b.emit(&StmtStorageDead{Local: loc.ID, Pos: endPos})
			}
		}
		b.terminate(&TermGoto{Target: continueBB})
	}
	// P165 / P140: Only merge body deferred state into post-loop state if the
	// loop body can actually reach exit (via fallthrough or break), preventing
	// an unconditional early `return` inside the loop from leaking defers.
	postLoopState := savedLoopState
	if bodyFellThrough {
		postLoopState = mergeBranchStates(postLoopState, b.snapshotBranchState())
	}
	b.restoreBranchState(postLoopState)
	b.mergeDeferredFromBlock(exitBB)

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
	// P57: Detect Go 1.23+ range-over-func iterators (`for range it` where
	// `it` has function type) so closure effects and captured borrows apply.
	isRangeFunc := false
	var rangeFuncSummary closureEffectSummary
	hasRangeFuncSummary := false
	if xt := b.info.TypeOf(s.X); xt != nil {
		if _, ok := types.Unalias(xt).Underlying().(*types.Signature); ok {
			isRangeFunc = true
		}
	}
	rangeMovesSrc := false
	rangeOriginSrc := rangeSrc
	if isRangeFunc {
		if hasRangeSrc && len(rangeSrc.Projections) == 0 {
			if ce, hasCE := b.closureEffects[rangeSrc.Base]; hasCE {
				rangeFuncSummary = ce
				hasRangeFuncSummary = true
			}
		} else if hasRangeSrc && len(rangeSrc.Projections) > 0 {
			// P127: Range over closure stored in struct field (`h.it`) or slice (`its[0]`).
			if ce, hasCE := b.fieldClosureEffects[rangeSrc.Key()]; hasCE {
				rangeFuncSummary = ce
				hasRangeFuncSummary = true
			} else if ce, hasCE := b.elemClosureEffects[rangeSrc.Base]; hasCE {
				rangeFuncSummary = ce
				hasRangeFuncSummary = true
			}
		} else if fl, ok := unwrapParens(s.X).(*ast.FuncLit); ok && fl.Body != nil {
			// P127: Materialize inline range-over-func FuncLit into a temp so
			// captured borrows stay live across the loop body and summary applies.
			tmp := b.newTemp(b.info.TypeOf(s.X), KindCopy, s.X.Pos())
			tp := LocalPlace(tmp)
			b.lowerFuncLitInto(fl, &tp)
			rangeSrc = tp
			rangeOriginSrc = tp
			hasRangeSrc = true
			if ce, hasCE := b.closureEffects[tmp]; hasCE {
				rangeFuncSummary = ce
				hasRangeFuncSummary = true
			}
			goto rangeBlocks
		} else {
			// P127: Materialize call-returned iterator (`for range makeIter(x.Borrow())`
			// or `for r := range makeRefIter(x.Borrow())`) into a temp so its
			// borrow origins stay live across the loop body and propagate to yielded vars.
			tmp := b.newTemp(b.info.TypeOf(s.X), KindCopy, s.X.Pos())
			tp := LocalPlace(tmp)
			b.lowerExprInto(s.X, &tp)
			rangeSrc = tp
			rangeOriginSrc = tp
			hasRangeSrc = true
			goto rangeBlocks
		}
	}
	// P11: Ranging by value (`for _, x := range xs`) over a slice/array/map of
	// move-only owned elements copies every element into x, consuming xs so a
	// second value-range loop cannot drop the same elements twice.
	// Index-only iteration (`for i := range xs`) and channel ranges do not move xs.
	if hasRangeSrc && !isRangeFunc {
		isChan := false
		isMap := false
		if xt := b.info.TypeOf(s.X); xt != nil {
			switch types.Unalias(xt).Underlying().(type) {
			case *types.Chan:
				isChan = true
			case *types.Map:
				isMap = true
			}
		}
		if !isChan && s.Value != nil {
			if ident, isBlank := s.Value.(*ast.Ident); !isBlank || ident.Name != "_" {
				if valType := b.info.TypeOf(s.Value); valType != nil {
					// P103: Use classifyTypeForBuilder so `for _, x := range xs`
					// inside generic `DrainTwice[T](xs []T)` moves `xs`.
					if vk, _, _ := b.classifyTypeForBuilder(valType); vk == KindOwned || vk == KindMut {
						rangeMovesSrc = true
					}
				}
			}
		}
		// P136_b: Ranging over a map with move-only owned/mut keys (`for k := range m`)
		// copies every key out of the map, consuming `m`.
		if isMap && s.Key != nil {
			if ident, isBlank := s.Key.(*ast.Ident); !isBlank || ident.Name != "_" {
				if keyType := b.info.TypeOf(s.Key); keyType != nil {
					if kk, _, _ := b.classifyTypeForBuilder(keyType); kk == KindOwned || kk == KindMut {
						rangeMovesSrc = true
					}
				}
			}
		}
	}
	if rangeMovesSrc {
		// P136_b: Always lower index subexpressions (e.g. `matrix[consumeIdx(x)]`)
		// before emitting the move of the ranged place.
		if len(rangeSrc.Projections) > 0 {
			b.lowerIndexSubexprs(s.X)
		}
		// Capture any borrow origins held by `rangeSrc` (e.g. `[]own.Mut[int]`)
		// BEFORE emitting `StmtMove{rangeSrc}` so `initRangeVar` can propagate
		// those origins to loop elements without triggering E001 on moved `rangeSrc`.
		srcKind := b.fn.Locals[rangeSrc.Base].Kind
		if srcKind == KindRef || srcKind == KindMut || b.localHoldsBorrow(rangeSrc.Base) {
			bk := b.borrowKindOfLocal(rangeSrc.Base)
			tmpKind := KindRef
			if bk == BorrowMut {
				tmpKind = KindMut
			}
			origTmp := b.newTemp(b.info.TypeOf(s.X), tmpKind, s.X.Pos())
			b.emit(&StmtReborrow{
				LoanID: -1,
				Target: origTmp,
				Source: rangeSrc.Base,
				Kind:   bk,
				Pos:    s.X.Pos(),
			})
			rangeOriginSrc = LocalPlace(origTmp)
		}
		movePos := s.X.Pos()
		if s.Value != nil {
			movePos = s.Value.Pos()
		} else if s.Key != nil {
			movePos = s.Key.Pos()
		}
		b.emit(&StmtMove{Place: rangeSrc, Reason: "consumed", Pos: movePos})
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
	if isRangeFunc && hasRangeFuncSummary {
		// P57: Range-over-func invokes the iterator closure before entering
		// the loop body; apply its effects once before the loop header so
		// drops/mutations before `yield` are visible inside the body and after
		// the loop without spuriously double-dropping on the loop back-edge.
		b.applyClosureSummary(rangeFuncSummary, s.X.Pos(), false)
	}
	headerBB := b.fn.NewBlock("range.header")
	bodyBB := b.fn.NewBlock("range.body")
	exitBB := b.fn.NewBlock("range.exit")

	b.terminate(&TermGoto{Target: headerBB})

	b.cur = headerBB
	b.terminate(&TermBranch{True: bodyBB, False: exitBB})

	bodyLocalStart := len(b.fn.Locals)
	b.targets = append(b.targets, branchTarget{
		label:          label,
		breakBB:        exitBB,
		continueBB:     headerBB,
		bodyLocalStart: bodyLocalStart,
	})

	savedRangeState := b.snapshotBranchState()
	b.cur = bodyBB
	rangeCarriesScoped := b.scopedParam >= 0 && b.exprCarriesScopedRef(s.X)
	rangeCarriesReadOnly := (len(b.readOnlyAliases) > 0 || len(b.readOnlyPlaces) > 0) && b.exprCarriesReadOnlyRef(s.X)
	b.initRangeVar(s.Key, s.Tok == token.DEFINE, rangeOriginSrc, hasRangeSrc, rangeCarriesScoped, rangeCarriesReadOnly, isRangeFunc, rangeFuncSummary, hasRangeFuncSummary)
	b.initRangeVar(s.Value, s.Tok == token.DEFINE, rangeOriginSrc, hasRangeSrc, rangeCarriesScoped, rangeCarriesReadOnly, isRangeFunc, rangeFuncSummary, hasRangeFuncSummary)
	if isRangeFunc && hasRangeSrc {
		b.activeRangeFuncIters = append(b.activeRangeFuncIters, rangeSrc)
	}
	b.lowerBlockStmt(s.Body)
	if isRangeFunc && hasRangeSrc {
		b.activeRangeFuncIters = b.activeRangeFuncIters[:len(b.activeRangeFuncIters)-1]
	}
	bodyFellThrough := !b.isTerminated()
	if bodyFellThrough {
		if isRangeFunc && hasRangeSrc {
			// Keep the range-over-func iterator and its captured borrows live
			// across every iteration of the loop body (P57).
			b.emit(&StmtRead{Place: rangeSrc, Pos: s.Body.Rbrace})
		}
		if isRangeFunc && hasRangeFuncSummary {
			// P127: Re-apply iterator reads/writes on the loop back-edge to model
			// code running inside the iterator between consecutive `yield` calls.
			for _, wp := range rangeFuncSummary.writes {
				if !rangeFuncSummary.capturedBorrows[wp.Key()] {
					b.emit(&StmtWrite{Place: wp, Pos: s.Body.Rbrace})
				}
			}
			for _, rp := range rangeFuncSummary.reads {
				if !rangeFuncSummary.capturedBorrows[rp.Key()] {
					b.emit(&StmtRead{Place: rp, Pos: s.Body.Rbrace})
				}
			}
		}
		endPos := s.Body.Rbrace
		for i := bodyLocalStart; i < len(b.fn.Locals); i++ {
			loc := b.fn.Locals[i]
			if !loc.IsTemp && !loc.IsParam && !b.isEscapedBorrow(loc.ID) {
				b.emit(&StmtStorageDead{Local: loc.ID, Pos: endPos})
			}
		}
		b.terminate(&TermGoto{Target: headerBB})
	}
	postRangeState := savedRangeState
	if bodyFellThrough {
		postRangeState = mergeBranchStates(postRangeState, b.snapshotBranchState())
	}
	b.restoreBranchState(postRangeState)
	b.mergeDeferredFromBlock(exitBB)

	b.targets = b.targets[:len(b.targets)-1]
	b.cur = exitBB
	if isRangeFunc && hasRangeSrc {
		b.emit(&StmtRead{Place: rangeSrc, Pos: s.X.Pos()})
	}
}

func (b *builder) initRangeVar(expr ast.Expr, isDef bool, rangeSrc Place, hasRangeSrc bool, rangeCarriesScoped bool, rangeCarriesReadOnly bool, isRangeFunc bool, rfSummary closureEffectSummary, hasRFSummary bool) {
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
		tgtLoc := b.fn.Locals[targetPlace.Base]
		// P130: Propagate scopedAliases/readOnlyAliases even when ranging over
		// a composite literal (`for _, g2 := range []own.Mut[int]{g}`).
		if rangeCarriesScoped && (ContainsRefType(tgtLoc.Type) || tgtLoc.Kind == KindRef || tgtLoc.Kind == KindMut || tgtLoc.Kind == KindOwned) {
			if b.scopedAliases == nil {
				b.scopedAliases = make(map[LocalID]bool)
			}
			b.scopedAliases[targetPlace.Base] = true
		}
		if rangeCarriesReadOnly && ContainsRefType(tgtLoc.Type) {
			if b.readOnlyAliases == nil {
				b.readOnlyAliases = make(map[LocalID]bool)
			}
			b.readOnlyAliases[targetPlace.Base] = true
			b.fn.Locals[targetPlace.Base].Kind = KindRef
			b.fn.Locals[targetPlace.Base].IsContainer = false
		}
	}
	if hasRangeSrc && len(targetPlace.Projections) == 0 {
		srcKind := b.fn.Locals[rangeSrc.Base].Kind
		tgtLoc := b.fn.Locals[targetPlace.Base]
		tgtKind := tgtLoc.Kind
		// P62: Propagate scopedAliases through `for _, row := range *p` when the
		// ranged collection aliases a scoped callback parameter (`own.With`/`WithMut`).
		if b.scopedParam >= 0 && b.scopedAliases[rangeSrc.Base] && ContainsRefType(tgtLoc.Type) {
			if b.scopedAliases == nil {
				b.scopedAliases = make(map[LocalID]bool)
			}
			b.scopedAliases[targetPlace.Base] = true
		}
		if isRangeFunc {
			// P127 / P157: For range-over-func iterators with a known closure body,
			// tie yielded loop variables ONLY to explicit `yield(...)` borrow origins
			// (never falsely tainting freshly yielded `own.Own[[]int]` or `[]int`).
			// For opaque call-returned iterators (e.g. `makeRefIter(x.Borrow())`),
			// propagate `rangeSrc` origins when the yielded type can carry a borrow.
			if hasRFSummary {
				if len(rfSummary.yieldedOrigins) > 0 && (tgtKind == KindRef || tgtKind == KindMut || typeContainsBorrow(tgtLoc.Type, b.reg) || isInterfaceType(tgtLoc.Type)) {
					for i, yo := range rfSummary.yieldedOrigins {
						if yo.isBorrow {
							b.addBorrow(targetPlace.Base, yo.place, yo.kind, expr.Pos())
						} else {
							b.addReborrowMerge(targetPlace.Base, yo.place.Base, yo.kind, expr.Pos(), i > 0)
						}
					}
					return
				}
				b.emit(&StmtInit{Target: targetPlace, Pos: expr.Pos()})
				return
			}
			if (tgtKind == KindRef || tgtKind == KindMut || typeContainsBorrow(tgtLoc.Type, b.reg)) && (srcKind == KindRef || srcKind == KindMut || b.localHoldsBorrow(rangeSrc.Base)) {
				bk := b.borrowKindOfLocal(rangeSrc.Base)
				if tgtKind == KindMut {
					bk = BorrowMut
				}
				b.addReborrow(targetPlace.Base, rangeSrc.Base, bk, expr.Pos())
				return
			}
			b.emit(&StmtInit{Target: targetPlace, Pos: expr.Pos()})
			return
		}
		// P39 / P34: Only emit a reborrow when the range target itself can carry
		// a borrow/reference; never treat scalar loop indices (`int`) or copied
		// scalar elements as reborrows of the ranged collection.
		if tgtKind == KindRef || tgtKind == KindMut || ((srcKind == KindRef || srcKind == KindMut) && ContainsRefType(tgtLoc.Type)) {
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
	bodyBBs := make([]BlockID, 0, len(body.List))
	defaultIdx := -1
	for i, st := range body.List {
		cc, ok := st.(*ast.CaseClause)
		if !ok {
			continue
		}
		clauses = append(clauses, cc)
		if cc.List == nil {
			defaultIdx = len(clauses) - 1
			bodyBBs = append(bodyBBs, b.fn.NewBlock("switch.default"))
		} else {
			bodyBBs = append(bodyBBs, b.fn.NewBlock(fmt.Sprintf("switch.case%d", i)))
		}
	}

	savedState := b.snapshotBranchState()
	hasMerged := defaultIdx < 0
	mergedState := savedState
	mergeCurrent := func() {
		cur := b.snapshotBranchState()
		if !hasMerged {
			mergedState = cur
			hasMerged = true
		} else {
			mergedState = mergeBranchStates(mergedState, cur)
		}
	}

	if hasTypeSwitchSrc {
		// Type switch: case lists are types, not evaluated expressions.
		switchTargets := make([]BlockID, len(bodyBBs))
		copy(switchTargets, bodyBBs)
		if defaultIdx < 0 {
			switchTargets = append(switchTargets, exitBB)
		}
		b.terminate(&TermSwitch{Targets: switchTargets})

		b.targets = append(b.targets, branchTarget{
			label:          label,
			breakBB:        exitBB,
			continueBB:     -1,
			bodyLocalStart: -1,
		})

		prevFallthrough := b.fallthroughB
		for i, cc := range clauses {
			b.cur = bodyBBs[i]
			b.restoreBranchState(savedState)
			b.mergeDeferredFromBlock(bodyBBs[i])
			if i+1 < len(bodyBBs) {
				b.fallthroughB = bodyBBs[i+1]
			} else {
				b.fallthroughB = exitBB
			}
			if obj, ok := b.info.Implicits[cc].(*types.Var); ok {
				id := b.ensureVar(obj, cc.Pos(), false)
				tp := LocalPlace(id)
				b.assignTypeAssertInto(typeSwitchSrc, &tp, cc.Pos())
			}
			for _, st := range cc.Body {
				if b.isTerminated() && !stmtContainsLabel(st) {
					continue
				}
				b.lowerStmt(st, "")
			}
			if !b.isTerminated() {
				mergeCurrent()
				b.terminate(&TermGoto{Target: exitBB})
			}
		}
		b.fallthroughB = prevFallthrough
		b.targets = b.targets[:len(b.targets)-1]
		if hasMerged {
			b.restoreBranchState(mergedState)
		} else {
			b.restoreBranchState(savedState)
		}
		b.mergeDeferredFromBlock(exitBB)
		b.cur = exitBB
		return
	}

	// P56 / P92: Expression switch evaluates non-default case expressions
	// sequentially top-to-bottom (`condBB[k]`), branching true to `bodyBB[k]`
	// and false to the next case's `condBB` (or `default` / `exitBB`), while
	// `fallthrough` jumps directly to `bodyBB[i+1]` skipping its condition list.
	var nonDefaultIndices []int
	condBBs := make(map[int]BlockID, len(clauses))
	for i, cc := range clauses {
		if cc.List != nil {
			nonDefaultIndices = append(nonDefaultIndices, i)
			condBBs[i] = b.fn.NewBlock(fmt.Sprintf("switch.cond%d", i))
		}
	}
	fallbackBB := exitBB
	if defaultIdx >= 0 {
		fallbackBB = bodyBBs[defaultIdx]
	}
	if len(nonDefaultIndices) > 0 {
		b.terminate(&TermGoto{Target: condBBs[nonDefaultIndices[0]]})
	} else {
		b.terminate(&TermGoto{Target: fallbackBB})
	}

	b.targets = append(b.targets, branchTarget{
		label:          label,
		breakBB:        exitBB,
		continueBB:     -1,
		bodyLocalStart: -1,
	})

	for idxPos, clauseIdx := range nonDefaultIndices {
		b.cur = condBBs[clauseIdx]
		b.restoreBranchState(savedState)
		for _, e := range clauses[clauseIdx].List {
			b.lowerExpr(e)
		}
		nextFalse := fallbackBB
		if idxPos+1 < len(nonDefaultIndices) {
			nextFalse = condBBs[nonDefaultIndices[idxPos+1]]
		}
		if !b.isTerminated() {
			b.terminate(&TermBranch{True: bodyBBs[clauseIdx], False: nextFalse})
		}
	}

	prevFallthrough := b.fallthroughB
	for i, cc := range clauses {
		b.cur = bodyBBs[i]
		b.restoreBranchState(savedState)
		b.mergeDeferredFromBlock(bodyBBs[i])
		if i+1 < len(bodyBBs) {
			b.fallthroughB = bodyBBs[i+1]
		} else {
			b.fallthroughB = exitBB
		}
		for _, st := range cc.Body {
			if b.isTerminated() && !stmtContainsLabel(st) {
				continue
			}
			b.lowerStmt(st, "")
		}
		if !b.isTerminated() {
			mergeCurrent()
			b.terminate(&TermGoto{Target: exitBB})
		}
	}
	b.fallthroughB = prevFallthrough

	b.targets = b.targets[:len(b.targets)-1]
	if hasMerged {
		b.restoreBranchState(mergedState)
	} else {
		b.restoreBranchState(savedState)
	}
	b.mergeDeferredFromBlock(exitBB)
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
		place     Place
		kind      OwnershipKind
		hasBorrow bool
		extraCaps []Place
		pos       token.Pos
	}
	pendingSends := make(map[int]pendingSend)
	for i, cc := range clauses {
		switch comm := cc.Comm.(type) {
		case *ast.SendStmt:
			b.lowerExpr(comm.Chan)
			b.emitGenericStaticForExpr(comm.Value, "chan send", comm.Pos())
			valType := b.info.TypeOf(comm.Value)
			if b.scopedParam >= 0 && ContainsRefType(valType) && b.exprCarriesScopedRef(comm.Value) {
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: comm.Pos()})
			}
			valKind, _, _ := classifyType(valType, b.reg)
			if p, ok := b.placeOf(comm.Value); ok {
				if len(p.Projections) > 0 {
					b.lowerIndexSubexprs(comm.Value)
				}
				var extraCaps []Place
				if len(p.Projections) == 0 {
					if ce, hasCE := b.closureEffects[p.Base]; hasCE {
						for _, cp := range b.closureCapturedOwnedPlaces(ce) {
							btmp := b.newTemp(nil, KindRef, comm.Value.Pos())
							b.addBorrow(btmp, cp, BorrowShared, comm.Value.Pos())
							extraCaps = append(extraCaps, LocalPlace(btmp))
						}
					}
				}
				effKind := b.fn.Locals[p.Base].Kind
				if len(p.Projections) > 0 {
					effKind = valKind
				}
				// Evaluate operand before selection (checks use-after-move/mut-borrow).
				b.emit(&StmtRead{Place: p, Pos: comm.Value.Pos()})
				pendingSends[i] = pendingSend{
					place:     p,
					kind:      effKind,
					hasBorrow: (len(p.Projections) == 0 || TypeCanHoldBorrow(valType)) && b.localHoldsBorrow(p.Base),
					extraCaps: extraCaps,
					pos:       comm.Value.Pos(),
				}
			} else if valKind == KindRef || valKind == KindMut {
				if p, ok := b.resolveOrMaterializePlace(comm.Value); ok {
					pendingSends[i] = pendingSend{place: p, kind: valKind, pos: comm.Value.Pos()}
				}
			} else if p, bk, hasBorrow := b.resolveBorrowArg(comm.Value); hasBorrow {
				k := KindRef
				if bk == BorrowMut {
					k = KindMut
				}
				pendingSends[i] = pendingSend{place: p, kind: k, pos: comm.Value.Pos()}
			} else if fl, ok := unwrapParens(comm.Value).(*ast.FuncLit); ok && fl.Body != nil {
				// P142_b / P142_c: Reject sending an inline closure literal capturing
				// a local borrow or owned value over a channel in a select case.
				b.buildClosureFunc(fl)
				var caps []Place
				seenCap := make(map[LocalID]bool)
				ast.Inspect(fl.Body, func(n ast.Node) bool {
					ident, ok := n.(*ast.Ident)
					if !ok || ident.Name == "_" {
						return true
					}
					if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
						if id, exists := b.vars[v]; exists && !seenCap[id] {
							if b.localHoldsBorrow(id) {
								seenCap[id] = true
								caps = append(caps, LocalPlace(id))
							} else if b.fn.Locals[id].Kind == KindOwned {
								seenCap[id] = true
								btmp := b.newTemp(nil, KindRef, ident.Pos())
								b.addBorrow(btmp, LocalPlace(id), BorrowShared, ident.Pos())
								caps = append(caps, LocalPlace(btmp))
							}
						}
					}
					return true
				})
				if len(caps) > 0 {
					pendingSends[i] = pendingSend{extraCaps: caps, pos: comm.Pos()}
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
		label:          label,
		breakBB:        exitBB,
		continueBB:     -1,
		bodyLocalStart: -1,
	})

	savedState := b.snapshotBranchState()
	hasMerged := false
	var mergedState builderBranchState
	mergeCurrent := func() {
		cur := b.snapshotBranchState()
		if !hasMerged {
			mergedState = cur
			hasMerged = true
		} else {
			mergedState = mergeBranchStates(mergedState, cur)
		}
	}
	b.branchDepth++
	for i, cc := range clauses {
		b.cur = caseBBs[i]
		b.restoreBranchState(savedState)
		// Transfer ownership / check borrow escape on the selected send case.
		if ps, hasSend := pendingSends[i]; hasSend {
			if len(ps.extraCaps) > 0 {
				b.emit(&StmtSpawn{Captured: ps.extraCaps, ViaChannel: true, Pos: ps.pos})
			}
			if ps.kind == KindRef || ps.kind == KindMut || ps.hasBorrow || (b.treatTypeParamsOwned && ps.kind == KindOwned) {
				b.emit(&StmtSpawn{Captured: []Place{ps.place}, ViaChannel: true, Pos: ps.pos})
			}
			if ps.kind == KindOwned {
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
			for lhsIdx, lhs := range as.Lhs {
				if ident, ok := lhs.(*ast.Ident); ok && ident.Name == "_" {
					continue
				}
				b.lowerIndexSubexprs(lhs)
				if p, ok := b.writeTargetPlaceOf(lhs); ok {
					if len(p.Projections) == 0 {
						// P142_c: Upgrade an `any`/interface LHS when receiving an owned/mut
						// value from a channel in `select` (`case a = <-ch:`).
						if lhsIdx == 0 && len(as.Rhs) > 0 && isInterfaceType(b.fn.Locals[p.Base].Type) {
							rhsType := b.info.TypeOf(as.Rhs[0])
							if u, ok := unwrapParens(as.Rhs[0]).(*ast.UnaryExpr); ok && u.Op == token.ARROW {
								if ct := b.info.TypeOf(u.X); ct != nil {
									if chT, ok := types.Unalias(ct).Underlying().(*types.Chan); ok {
										rhsType = chT.Elem()
									}
								}
							}
							if rk, _, _ := b.classifyTypeForBuilder(rhsType); rk == KindOwned || rk == KindMut {
								b.upgradeLocalKind(p.Base, rk)
							}
						}
						b.emit(&StmtInit{Target: p, Pos: as.Pos()})
					} else {
						// P167: Reinitializing a dropped struct field via `case p.A = <-ch:`
						// restores `p.A` to initialized state.
						if p.Projections[len(p.Projections)-1].Kind == ProjField {
							b.emit(&StmtInit{Target: p, Pos: as.Pos()})
						}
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
			mergeCurrent()
			b.terminate(&TermGoto{Target: exitBB})
		}
	}
	b.branchDepth--

	b.targets = b.targets[:len(b.targets)-1]
	if hasMerged {
		b.restoreBranchState(mergedState)
	} else {
		b.restoreBranchState(savedState)
	}
	b.mergeDeferredFromBlock(exitBB)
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
			} else if b.ownsScopedParam && b.scopedParam >= 0 && b.exprCarriesScopedRef(res) && !b.isFreshCloneStructReturn(res) {
				// P120: Returning `*p` (or a value containing type param T) out of
				// `own.With` / `own.WithMut` during generic body inference records
				// `RequiresValueCopy[T]` rather than rejecting the generic definition itself.
				if b.treatTypeParamsOwned && len(allTypeParamsInType(resType)) > 0 {
					for _, tp := range allTypeParamsInType(resType) {
						b.emit(&StmtGenericBoundError{
							Kind:      GenericValueCopyRequired,
							FuncName:  "With",
							TypeParam: tp.Obj().Name(),
							TypeArg:   tp.Obj().Name(),
							Pos:       res.Pos(),
						})
					}
				} else {
					// P04 / P109: Reject returning any reference-bearing or move-only value
					// carrying the scoped param/guard, except a by-value struct in `own.Clone`
					// whose ref fields were cloned.
					b.returnedScopedRef = true
					b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: res.Pos()})
				}
			}
			if p, ok := b.placeOf(res); ok {
				if len(p.Projections) > 0 {
					b.lowerIndexSubexprs(res)
					resKind, _, _ := b.classifyTypeForBuilder(resType)
					// P70: Preserve borrow/param origins on ref-bearing field returns
					// (`return b.Buf` for `//borrow:params=ref,ref returns=ref:param:0`);
					// only strip origins for non-ref copyable fields (`return v.Label`).
					if resKind == KindCopy && !ContainsRefType(resType) {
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
	// P55 / P141: Replay any deferred assignments to named return variables
	// (including struct fields like `res.R = x.Borrow()`) right before
	// StmtReturn so returning a local borrow triggers E007.
	b.replayDeferredNamedAssigns()
	// P102: Escaping a mutating/dropping closure that captures a local KindOwned
	// value via `return f` or `return f, x` attaches a borrow of each captured
	// owned place onto `f` right before StmtReturn (catching E007 / E006 / E001).
	for _, v := range vals {
		if len(v.Projections) == 0 {
			if ce, hasCE := b.closureEffects[v.Base]; hasCE {
				for _, cp := range b.closureCapturedOwnedPlaces(ce) {
					b.addBorrow(v.Base, cp, BorrowShared, s.Pos())
				}
			}
		}
	}
	// P127_b: Returning from inside a `for ... := range it` body resumes the
	// iterator closure (`yield` returns false) before the outer function returns,
	// so the iterator and its captured borrows remain live up to the return.
	for _, iterPlace := range b.activeRangeFuncIters {
		b.emit(&StmtRead{Place: iterPlace, Pos: s.Pos()})
	}
	// P55: Emit StmtReturn BEFORE emitEscapedBorrowReads so any active deferred
	// borrows remain live across `return x`, catching `r := x.Borrow(); defer read(r); return x` (E006).
	b.emit(&StmtReturn{Values: vals, Pos: s.Pos()})
	b.emitEscapedBorrowReads(s.Pos())
	b.terminate(&TermReturn{})
}

func (b *builder) lowerIncDecStmt(s *ast.IncDecStmt) {
	b.lowerIndexSubexprs(s.X)
	if p, ok := b.writeTargetPlaceOf(s.X); ok {
		if b.isReadOnlyPlacePrefix(p) {
			b.emitReadOnlyPlaceWrite(s.Pos())
		}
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
				b.recordDeferredToBlock(b.targets[i].breakBB)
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
				// P166: Emit StmtStorageDead for locals declared inside the loop
				// body before jumping to the next iteration (skipping locals kept
				// live by a defer registered in the loop body).
				if b.targets[i].bodyLocalStart >= 0 {
					for j := b.targets[i].bodyLocalStart; j < len(b.fn.Locals); j++ {
						loc := b.fn.Locals[j]
						if !loc.IsTemp && !loc.IsParam && !b.isEscapedBorrow(loc.ID) {
							b.emit(&StmtStorageDead{Local: loc.ID, Pos: s.Pos()})
						}
					}
				}
				b.terminate(&TermGoto{Target: b.targets[i].continueBB})
				return
			}
		}
	case token.FALLTHROUGH:
		if b.fallthroughB >= 0 {
			b.recordDeferredToBlock(b.fallthroughB)
			b.terminate(&TermGoto{Target: b.fallthroughB})
		}
	case token.GOTO:
		if s.Label != nil {
			labelBB := b.getOrCreateLabelBlock(s.Label.Name)
			b.recordDeferredToBlock(labelBB)
			if b.loweredBlocks[labelBB] {
				b.spliceBackwardGotoDefers(labelBB, s.Pos())
			}
			b.terminate(&TermGoto{Target: labelBB})
		}
	}
}

// lowerValueArg lowers an expression being stored into a field, slice, channel,
// or passed by value: moves owned places, flags escaping Mut.Ptr(), otherwise lowers as a normal expression.
func (b *builder) lowerValueArg(expr ast.Expr, reason string) {
	if p, ok := b.placeOf(expr); ok {
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(expr)
			if k, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(expr)); k == KindOwned || k == KindMut {
				b.emit(&StmtMove{Place: p, Reason: reason, Pos: expr.Pos()})
				return
			}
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

func isInterfaceType(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := types.Unalias(t).Underlying().(*types.Interface)
	return ok
}

// lowerExprInto lowers rhs and binds its result into target.
func (b *builder) lowerExprInto(rhs ast.Expr, target *Place) {
	rhs = unwrapParens(rhs)

	if target != nil && len(target.Projections) == 0 {
		delete(b.methodVals, target.Base)
		delete(b.methodExprs, target.Base)
		delete(b.closureEffects, target.Base)
		// P155 / P160: Reassigning a closure/method-value/method-expr/cloned-mutex
		// variable clears any stale binding even inside branches (since lowerIfStmt
		// snapshots, restores, and merges branch state cleanly).
		b.clearMutexAlias(*target)
	}

	// P152 / P155_b: Reassigning a local interface or non-readOnly slice/map/ptr
	// variable at top level resets any sticky KindOwned/KindRef/KindMut from a
	// previous boxed value or terminated branch.
	if target != nil && len(target.Projections) == 0 && b.branchDepth == 0 && !b.fn.Locals[target.Base].IsParam {
		if !b.readOnlyAliases[target.Base] && b.fn.Locals[target.Base].Kind != KindCopy {
			baseKind, _, _ := b.classifyTypeForBuilder(b.fn.Locals[target.Base].Type)
			if baseKind == KindCopy {
				b.fn.Locals[target.Base].Kind = KindCopy
				b.fn.Locals[target.Base].IsContainer = false
			}
		}
	}

	// P21: When a move-only owned value (e.g. `own.Own[T]`) is boxed into an
	// interface local (`var i any = own.New(...)`), upgrade the interface local
	// to KindOwned so copying, passing twice, or asserting twice is rejected.
	if target != nil && len(target.Projections) == 0 {
		if b.fn.Locals[target.Base].Kind == KindCopy && isInterfaceType(b.fn.Locals[target.Base].Type) {
			rhsKind, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(rhs))
			if rhsKind == KindOwned {
				b.fn.Locals[target.Base].Kind = KindOwned
			} else if sp, ok := b.placeOf(rhs); ok && len(sp.Projections) == 0 && b.fn.Locals[sp.Base].Kind == KindOwned {
				b.fn.Locals[target.Base].Kind = KindOwned
			}
		}
	}

	// Method value & method expression bindings:
	// - `closeFile := f.Close` records the bound receiver + method selection.
	// - `dropFn := (*own.Own[int]).Drop` records the method expression so
	//   subsequent calls `dropFn(&x)` enforce `own` / schema contracts (P44).
	if selExpr, ok := rhs.(*ast.SelectorExpr); ok && target != nil && len(target.Projections) == 0 {
		b.checkGenericInstantiation(selExpr, rhs.Pos())
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodExpr {
			ownTypeName, _, isOwn := resolveOwnMethodSelection(sel)
			if !isOwn {
				_, ownTypeName, _ = namedTypeInfo(sel.Recv())
			}
			b.methodExprs[target.Base] = []boundMethodExpr{{
				recvType:   sel.Recv(),
				sel:        sel,
				typeName:   ownTypeName,
				methodName: selExpr.Sel.Name,
				isOwn:      isOwn,
			}}
			b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
			return
		}
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X); hasRecv {
				ownType, embFields, isOwn := resolveOwnMethodSelection(sel)
				if isOwn {
					for _, ef := range embFields {
						recvPlace = recvPlace.WithField(ef)
					}
				} else {
					ownType = ""
				}
				b.methodVals[target.Base] = []boundMethodVal{{
					recvPlace:  recvPlace,
					recvType:   sel.Recv(),
					sel:        sel,
					methodName: selExpr.Sel.Name,
					ownType:    ownType,
				}}
				recvKind := b.fn.Locals[recvPlace.Base].Kind
				if recvKind == KindRef || recvKind == KindMut {
					bk := BorrowShared
					if recvKind == KindMut {
						bk = BorrowMut
					}
					b.addReborrow(target.Base, recvPlace.Base, bk, rhs.Pos())
					return
				}
				// P125: Binding a read-only method value on a local Own (e.g. `f := x.Get`)
				// captures `&x` as a shared borrow so dropping `x`, returning `(f, x)`, or
				// storing `x.Get` in a global triggers E006/E007 while P91 (`r := x.Borrow();
				// get := x.Get`) remains valid because both are shared borrows!
				if recvKind == KindOwned && isOwn && ownType == "Own" && isReadOnlyOwnMethod(sel.Recv(), selExpr.Sel.Name) {
					b.addBorrow(target.Base, recvPlace, BorrowShared, rhs.Pos())
					return
				}
				b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
				return
			}
		}
	}

	if call, ok := rhs.(*ast.CallExpr); ok {
		// Go type conversion `T(arg)` (e.g. `own.Ref[int](x.Borrow())` or `any(r)`):
		// copying conversions (`string([]byte)`, `[]byte(string)`, `string([]rune)`,
		// `[]rune(string)`) allocate an independent copy (P81); all other conversions
		// preserve borrow origins, kinds, and move semantics directly into target.
		if len(call.Args) == 1 && b.info != nil {
			if tv, ok := b.info.Types[call.Fun]; ok && tv.IsType() {
				if isCopyingConversion(tv.Type, b.info.TypeOf(call.Args[0])) {
					b.lowerExpr(call.Args[0])
					b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
					return
				}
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
		// P135: Reject escaping a field/element pointer derived from `m.Ptr()`
		// (e.g. `p := &m.Ptr().A`).
		if mp, okMP := b.mutPtrRootPlace(unary.X); okMP {
			b.emit(&StmtRawPtrEscape{Place: mp, Pos: rhs.Pos()})
		}
		if p, ok := b.placeOf(unary.X); ok {
			bkind := BorrowMut
			// P93: Only treat `&x` as a read-only shared borrow when the base is
			// an actual non-container KindRef (e.g. own.With param), NOT a mutable
			// local struct that happens to contain a Ref field (`&v.Val`).
			if b.fn.Locals[p.Base].Kind == KindRef && !b.fn.Locals[p.Base].IsContainer {
				bkind = BorrowShared
			}
			b.addBorrow(target.Base, p, bkind, rhs.Pos())
			// P133: Taking `&s.R` where `s` holds an inner borrow (e.g. `y.Borrow()`)
			// must also propagate `s`'s inner borrow origins to `p` so mutating `y`
			// while `*p` is live is caught.
			if len(p.Projections) > 0 && b.localHoldsBorrow(p.Base) && TypeCanHoldBorrow(b.info.TypeOf(unary.X)) {
				b.emit(&StmtReborrow{
					LoanID: -1,
					Target: target.Base,
					Source: p.Base,
					Kind:   b.borrowKindOfLocal(p.Base),
					Merge:  true,
					Pos:    rhs.Pos(),
				})
			}
			return
		}
		if lit, ok := unwrapParens(unary.X).(*ast.CompositeLit); ok {
			b.lowerCompositeLitInto(lit, target)
			// P139: `&OwnedStruct{...}` owns a fresh heap-allocated owned value.
			if litKind, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(lit)); litKind == KindOwned && len(target.Projections) == 0 && b.fn.Locals[target.Base].Kind == KindCopy {
				b.fn.Locals[target.Base].Kind = KindOwned
			}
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

	// Slice expression: `sub := sl[low:high]` aliases `sl`'s backing array,
	// moves `[]Own`/`[]Mut` (P49), preserves read-only KindRef on `(*p)[:]`,
	// and preserves borrow origins on call results like `buf.Bytes()[:1]` (P49).
	if se, ok := rhs.(*ast.SliceExpr); ok && len(target.Projections) == 0 {
		b.lowerExpr(se.Low)
		b.lowerExpr(se.High)
		b.lowerExpr(se.Max)
		if basePlace, ok := b.placeOf(se.X); ok {
			baseKind := b.fn.Locals[basePlace.Base].Kind
			if len(basePlace.Projections) > 0 {
				baseKind, _, _ = b.classifyTypeForBuilder(b.info.TypeOf(se.X))
			}
			if baseKind == KindOwned || baseKind == KindMut {
				b.emit(&StmtAssign{
					Target: *target,
					Source: basePlace,
					IsMove: true,
					Pos:    rhs.Pos(),
				})
				return
			}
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
		} else if srcPlace, hasSrc := b.resolveOrMaterializePlace(se.X); hasSrc {
			srcKind := b.fn.Locals[srcPlace.Base].Kind
			if srcKind == KindRef || srcKind == KindMut || srcKind == KindOwned || b.localHoldsBorrow(srcPlace.Base) {
				if (srcKind == KindRef || srcKind == KindMut) && b.fn.Locals[target.Base].Kind == KindCopy {
					b.upgradeLocalKind(target.Base, srcKind)
				}
				b.emit(&StmtAssign{
					Target: *target,
					Source: srcPlace,
					IsMove: srcKind == KindOwned || srcKind == KindMut,
					Pos:    rhs.Pos(),
				})
				return
			}
			b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
			return
		}
		b.lowerExpr(se.X)
		b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
		return
	}

	// P63: Check generic function-value instantiations (e.g. `fn := Dup[own.Own[[]int]]`).
	switch rhs.(type) {
	case *ast.IndexExpr, *ast.IndexListExpr:
		b.checkGenericInstantiation(rhs, rhs.Pos())
	}

	// Plain place assignment: `b := a` or `b = a`.
	// Both Owned values and exclusive Mut handles are move-only (like Rust `&mut T`).
	if srcPlace, ok := b.placeOf(rhs); ok {
		if len(srcPlace.Projections) > 0 {
			b.lowerIndexSubexprs(rhs)
		}
		if len(srcPlace.Projections) == 0 && len(target.Projections) == 0 {
			if mv, hasMV := b.methodVals[srcPlace.Base]; hasMV {
				b.methodVals[target.Base] = append([]boundMethodVal(nil), mv...)
			}
			if me, hasME := b.methodExprs[srcPlace.Base]; hasME {
				b.methodExprs[target.Base] = append([]boundMethodExpr(nil), me...)
			}
			if ce, hasCE := b.closureEffects[srcPlace.Base]; hasCE {
				b.recordClosureEffect(target.Base, ce)
			}
		}
		rhsType := b.info.TypeOf(rhs)
		effKind := b.fn.Locals[srcPlace.Base].Kind
		if len(srcPlace.Projections) > 0 {
			effKind, _, _ = b.classifyTypeForBuilder(rhsType)
			// Reading a plain copy field/element from a struct/container (e.g. `lbl := v.Label`
			// or `a := t.ID`): emit StmtRead + StmtInit so we neither falsely move the field
			// nor attach the container's borrow origins to `lbl`.
			if effKind == KindCopy && !ContainsRefType(rhsType) {
				b.emit(&StmtRead{Place: srcPlace, Pos: rhs.Pos()})
				b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
				return
			}
			// P70: Copying a ref-bearing field (e.g. `s := h.Buf`) from a read-only
			// non-container `//borrow:params=ref` / `recv=ref` parameter preserves
			// read-only `KindRef` on the alias so `s[0] = 'X'` reports E004.
			if effKind == KindCopy && b.fn.Locals[srcPlace.Base].Kind == KindRef && !b.fn.Locals[srcPlace.Base].IsContainer && ContainsRefType(rhsType) {
				effKind = KindRef
			}
		}
		isMove := effKind == KindOwned || effKind == KindMut
		if (effKind == KindRef || effKind == KindMut) && b.fn.Locals[target.Base].Kind == KindCopy {
			// P155_b: Inside a branch, read-only slice/map aliases (`s = *p`) are
			// tracked flow-sensitively via `readOnlyAliases`, so do not permanently
			// mutate `s.Kind` if the branch may terminate early.
			if !(b.branchDepth > 0 && effKind == KindRef && b.readOnlyAliases[target.Base]) {
				b.upgradeLocalKind(target.Base, effKind)
			}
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

	// Binary/unary expressions, field/index extraction from calls (e.g. `s := x.BorrowMut().Ptr().S`
	// or `s := x.Borrow().Deref().S`, P60): mark inEscaping when the resulting expression is
	// reference-bearing so extracted slices/maps/pointers trigger E011/E010 while scalar reads pass.
	prevEsc := b.inEscaping
	if ContainsRefType(b.info.TypeOf(rhs)) && !b.isFreshSliceExpr(rhs) {
		b.inEscaping = true
	}
	b.lowerExpr(rhs)
	b.inEscaping = prevEsc
	b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
}

func (b *builder) lowerCompositeLitInto(lit *ast.CompositeLit, target *Place) {
	type borrowElem struct {
		local LocalID
		place Place
		kind  BorrowKind
		move  bool
		pos   token.Pos
	}
	var borrows []borrowElem
	consumesLocalMustDrop := false
	storesOwnedInIfaceField := false
	var mustDropFields []string
	var refAliases []Place

	isStructLit := false
	var structType *types.Struct
	structFieldTypes := make(map[string]types.Type)
	if litType := b.info.TypeOf(lit); litType != nil {
		if st, ok := types.Unalias(litType).Underlying().(*types.Struct); ok {
			isStructLit = true
			structType = st
			for i := 0; i < st.NumFields(); i++ {
				f := st.Field(i)
				structFieldTypes[f.Name()] = f.Type()
			}
		}
	}

	lowerElem := func(expr ast.Expr, fieldName string) {
		elemType := b.info.TypeOf(expr)
		elemKind, _, _ := b.classifyTypeForBuilder(elemType)
		if isStructLit && fieldName != "" && isInterfaceType(structFieldTypes[fieldName]) {
			if elemKind == KindOwned {
				storesOwnedInIfaceField = true
			} else if sp, ok := b.placeOf(expr); ok && len(sp.Projections) == 0 && b.fn.Locals[sp.Base].Kind == KindOwned {
				storesOwnedInIfaceField = true
			}
		}
		if p, ok := b.placeOf(expr); ok {
			loc := b.fn.Locals[p.Base]
			if loc.MustDrop && !loc.IsParam && len(p.Projections) == 0 {
				if isStructLit && fieldName != "" {
					mustDropFields = append(mustDropFields, fieldName)
				} else {
					consumesLocalMustDrop = true
				}
			}
			effKind := loc.Kind
			if len(p.Projections) > 0 {
				effKind = elemKind
			}
			// P105: Only emit trailing $alias tracking for plain KindCopy HasRef
			// values; KindRef/KindMut/KindOwned elements are already handled below
			// (avoiding a post-move StmtAssign on `p := &y` in `Node{P: p}`).
			if loc.HasRef && len(p.Projections) == 0 && effKind == KindCopy {
				refAliases = append(refAliases, p)
			}
			if effKind == KindRef || effKind == KindMut {
				bkind := BorrowShared
				isMutMove := effKind == KindMut
				if isMutMove {
					bkind = BorrowMut
				}
				borrows = append(borrows, borrowElem{local: p.Base, place: p, kind: bkind, move: isMutMove, pos: expr.Pos()})
				if !isMutMove {
					b.emit(&StmtRead{Place: p, Pos: expr.Pos()})
				}
				return
			}
			// P26: Record closure/method-value effects stored in struct fields (e.g. `Holder{fn: f}`).
			if isStructLit && fieldName != "" && len(p.Projections) == 0 && len(target.Projections) == 0 {
				if ce, hasCE := b.closureEffects[p.Base]; hasCE {
					if b.fieldClosureEffects == nil {
						b.fieldClosureEffects = make(map[string]closureEffectSummary)
					}
					b.fieldClosureEffects[target.WithField(fieldName).Key()] = ce
				}
			}
			b.lowerValueArg(expr, "composite literal")
			return
		}
		// P139: Composite literal elements taking `&StructLit{...}` or `&local`
		// (e.g. `[]*RefBox{&RefBox{R: x.Borrow()}}`, `MutPairPtr{A: &MutBox{M: m}, B: &MutBox{M: m}}`,
		// `OwnPtrBox{P: &x}`, `EmbPtrOuter{EmbInner: &EmbInner{A: own.New(1)}}`).
		if unary, ok := unwrapParens(expr).(*ast.UnaryExpr); ok && unary.Op == token.AND {
			if innerLit, isLit := unwrapParens(unary.X).(*ast.CompositeLit); isLit {
				tmp := b.newTemp(b.info.TypeOf(innerLit), KindCopy, expr.Pos())
				tp := LocalPlace(tmp)
				b.lowerCompositeLitInto(innerLit, &tp)
				if b.localHoldsBorrow(tmp) || b.fn.Locals[tmp].Kind == KindRef || b.fn.Locals[tmp].Kind == KindMut {
					bk := b.borrowKindOfLocal(tmp)
					borrows = append(borrows, borrowElem{local: tmp, place: tp, kind: bk, move: bk == BorrowMut, pos: expr.Pos()})
				}
				if innerKind, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(innerLit)); innerKind == KindOwned {
					storesOwnedInIfaceField = true
				}
				return
			}
			if p, okP := b.placeOf(unary.X); okP {
				baseKind := b.fn.Locals[p.Base].Kind
				if baseKind == KindOwned || baseKind == KindMut || baseKind == KindRef {
					bk := BorrowMut
					tmpKind := KindMut
					if baseKind == KindRef && !b.fn.Locals[p.Base].IsContainer {
						bk = BorrowShared
						tmpKind = KindRef
					}
					tmp := b.newTemp(elemType, tmpKind, expr.Pos())
					b.addBorrow(tmp, p, bk, expr.Pos())
					borrows = append(borrows, borrowElem{local: tmp, place: LocalPlace(tmp), kind: bk, pos: expr.Pos()})
					return
				}
			}
		}
		// P125: Record bound method values stored in struct fields or slices
		// (`GetterHolder{fn: r.Deref}`, `SetterHolder{fn: x.Set}`, `[]func(int){x.Set}`).
		if selExpr, ok := unwrapParens(expr).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
				if recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X); hasRecv {
					ownType, embFields, isOwn := resolveOwnMethodSelection(sel)
					if isOwn {
						for _, ef := range embFields {
							recvPlace = recvPlace.WithField(ef)
						}
					} else {
						ownType = ""
					}
					mv := boundMethodVal{
						recvPlace:  recvPlace,
						recvType:   sel.Recv(),
						sel:        sel,
						methodName: selExpr.Sel.Name,
						ownType:    ownType,
					}
					if len(target.Projections) == 0 {
						if isStructLit && fieldName != "" {
							if b.fieldMethodVals == nil {
								b.fieldMethodVals = make(map[string]boundMethodVal)
							}
							b.fieldMethodVals[target.WithField(fieldName).Key()] = mv
						} else {
							if b.elemMethodVals == nil {
								b.elemMethodVals = make(map[LocalID]boundMethodVal)
							}
							b.elemMethodVals[target.Base] = mv
						}
					}
					recvKind := b.fn.Locals[recvPlace.Base].Kind
					if recvKind == KindRef || recvKind == KindMut {
						bk := BorrowShared
						if recvKind == KindMut {
							bk = BorrowMut
						}
						borrows = append(borrows, borrowElem{local: recvPlace.Base, place: recvPlace, kind: bk, pos: expr.Pos()})
					} else if recvKind == KindOwned && isOwn && ownType == "Own" && isReadOnlyOwnMethod(sel.Recv(), selExpr.Sel.Name) {
						tmp := b.newTemp(elemType, KindRef, expr.Pos())
						b.addBorrow(tmp, recvPlace, BorrowShared, expr.Pos())
						borrows = append(borrows, borrowElem{local: tmp, place: LocalPlace(tmp), kind: BorrowShared, pos: expr.Pos()})
					}
					return
				}
			}
		}
		// P26 / P58 / P59 / P154_B: Record inline closure literals stored directly in
		// struct fields (`Holder{fn: func()...}`) or slices/maps (`[]func(){func()...}`),
		// and propagate any local borrow origins captured by the closure.
		if fl, ok := unwrapParens(expr).(*ast.FuncLit); ok && fl.Body != nil {
			prevClosures := len(b.closures)
			b.buildClosureFunc(fl)
			var summary closureEffectSummary
			hasSummary := false
			if len(b.closures) > prevClosures && len(target.Projections) == 0 {
				summary = b.summarizeClosure(fl, b.closures[prevClosures])
				hasSummary = true
			}
			// P59: Any borrow captured by an inline closure inside a composite
			// literal ties the composite literal to that borrow origin.
			seenFlCap := make(map[LocalID]bool)
			ast.Inspect(fl.Body, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if !ok || ident.Name == "_" {
					return true
				}
				if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
					if id, exists := b.vars[v]; exists && !seenFlCap[id] {
						seenFlCap[id] = true
						if b.localHoldsBorrow(id) {
							borrows = append(borrows, borrowElem{
								local: id,
								place: LocalPlace(id),
								kind:  b.borrowKindOfLocal(id),
								pos:   ident.Pos(),
							})
							// P154_B: Record captured borrow in summary.capturedBorrows so
							// invoking `h.fn()` or `fs[0]()` uses the container's own capture loan.
							if summary.capturedBorrows == nil {
								summary.capturedBorrows = make(map[string]bool)
							}
							summary.capturedBorrows[LocalPlace(id).Key()] = true
						}
					}
				}
				return true
			})
			if hasSummary {
				if isStructLit && fieldName != "" {
					if b.fieldClosureEffects == nil {
						b.fieldClosureEffects = make(map[string]closureEffectSummary)
					}
					b.fieldClosureEffects[target.WithField(fieldName).Key()] = summary
				} else {
					// Slice/array/map of closures (P58 / P127 / P154_B).
					if b.elemClosureEffects == nil {
						b.elemClosureEffects = make(map[LocalID]closureEffectSummary)
					}
					if prev, exists := b.elemClosureEffects[target.Base]; exists {
						b.elemClosureEffects[target.Base] = mergeClosureSummaries(prev, summary)
					} else {
						b.elemClosureEffects[target.Base] = summary
					}
					if prev, exists := b.closureEffects[target.Base]; exists {
						b.closureEffects[target.Base] = mergeClosureSummaries(prev, summary)
					} else {
						b.recordClosureEffect(target.Base, summary)
					}
				}
			}
			return
		}
			if elemKind == KindRef || elemKind == KindMut || typeContainsBorrow(elemType, b.reg) {
			tmp := b.newTemp(elemType, elemKind, expr.Pos())
			tp := LocalPlace(tmp)
			b.lowerExprInto(expr, &tp)
			if elemKind == KindRef || elemKind == KindMut || b.localHoldsBorrow(tmp) {
				bkind := b.borrowKindOfLocal(tmp)
				if elemKind == KindMut {
					bkind = BorrowMut
				}
				borrows = append(borrows, borrowElem{local: tmp, kind: bkind, pos: expr.Pos()})
			}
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
	if storesOwnedInIfaceField && len(target.Projections) == 0 && b.fn.Locals[target.Base].Kind == KindCopy {
		b.fn.Locals[target.Base].Kind = KindOwned
	}

	if len(borrows) == 0 {
		b.emit(&StmtInit{Target: *target, Pos: lit.Pos()})
	} else {
		for i, be := range borrows {
			if be.move {
				// P27: Moving an exclusive own.Mut into a composite literal transfers
				// its underlying loan origins without issuing a self-conflicting loan
				// on the moved variable itself.
				if b.fn.Locals[target.Base].Kind == KindCopy || b.fn.Locals[target.Base].Kind == KindRef {
					b.upgradeLocalKind(target.Base, KindMut)
				}
				b.emit(&StmtReborrow{
					LoanID: -1,
					Target: target.Base,
					Source: be.local,
					Kind:   be.kind,
					Merge:  i > 0,
					Pos:    be.pos,
				})
			} else {
				b.addReborrowMerge(target.Base, be.local, be.kind, be.pos, i > 0)
			}
		}
		for _, be := range borrows {
			if be.move {
				b.emit(&StmtMove{Place: be.place, Reason: "composite literal", Pos: be.pos})
			}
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
	// P123: Also map transitively captured outer variables (e.g. `x` referenced
	// indirectly via an outer closure `dropX` passed to `call(dropX)` inside `fl`).
	for _, cl := range cfn.Locals {
		if !cl.IsCapturedOuter {
			continue
		}
		if _, already := closureToOuter[cl.ID]; already {
			continue
		}
		for v, oid := range b.vars {
			if v.Name() == cl.Name {
				closureToOuter[cl.ID] = oid
				break
			}
		}
	}

	seenMustDrop := make(map[string]bool)
	seenMayDrop := make(map[string]bool)
	seenIntake := make(map[string]bool)
	seenWrite := make(map[string]bool)
	seenRead := make(map[string]bool)
	mapPlace := func(p Place) (Place, bool) {
		oid, ok := closureToOuter[p.Base]
		if !ok {
			return Place{}, false
		}
		return Place{Base: oid, Projections: append([]Projection(nil), p.Projections...)}, true
	}
	recordDrop := func(op Place, must bool) {
		k := op.Key()
		if must {
			if !seenMustDrop[k] {
				seenMustDrop[k] = true
				summary.mustDrops = append(summary.mustDrops, op)
			}
		} else {
			if !seenMustDrop[k] && !seenMayDrop[k] {
				seenMayDrop[k] = true
				summary.mayDrops = append(summary.mayDrops, op)
			}
		}
	}
	for _, bb := range cfn.Blocks {
		for _, st := range bb.Stmts {
			switch s := st.(type) {
			case *StmtDrop:
				if !s.Deferred {
					if op, ok := mapPlace(s.Place); ok {
						always := false
						if len(op.Projections) == 0 {
							always, _ = b.stmtsAlwaysDrop(fl.Body.List, op.Base)
						}
						recordDrop(op, always)
					}
				}
			case *StmtMove:
				if op, ok := mapPlace(s.Place); ok {
					always := false
					if len(op.Projections) == 0 {
						always, _ = b.stmtsAlwaysDrop(fl.Body.List, op.Base)
					}
					recordDrop(op, always)
					if s.Reason == "own.New()" || s.Reason == "own.NewShared()" || s.Reason == "own.NewMutex()" || s.Reason == "own.NewRWMutex()" || s.Reason == "Set()" || s.Reason == "Replace()" {
						if !seenIntake[op.Key()] {
							seenIntake[op.Key()] = true
							summary.ownershipIntakes = append(summary.ownershipIntakes, op)
						}
					}
				}
			case *StmtAssign:
				if !s.InitOnly && s.IsMove {
					if op, ok := mapPlace(s.Source); ok {
						always := false
						if len(op.Projections) == 0 {
							always, _ = b.stmtsAlwaysDrop(fl.Body.List, op.Base)
						}
						recordDrop(op, always)
					}
				}
			case *StmtWrite:
				if op, ok := mapPlace(s.Place); ok && !seenWrite[op.Key()] {
					seenWrite[op.Key()] = true
					summary.writes = append(summary.writes, op)
				}
			case *StmtBorrow:
				if op, ok := mapPlace(s.Borrowed); ok {
					if s.Kind == BorrowMut && !seenWrite[op.Key()] {
						seenWrite[op.Key()] = true
						summary.writes = append(summary.writes, op)
					} else if !seenRead[op.Key()] {
						seenRead[op.Key()] = true
						summary.reads = append(summary.reads, op)
					}
				}
			case *StmtRead:
				if op, ok := mapPlace(s.Place); ok && !seenRead[op.Key()] {
					seenRead[op.Key()] = true
					summary.reads = append(summary.reads, op)
				}
			}
		}
	}
	// Transitively fold effects of captured outer closures & bound method values invoked inside fl.Body.
	for _, oid := range calledOuterClosures {
		ce := b.closureEffects[oid]
		for _, op := range ce.mustDrops {
			recordDrop(op, false)
		}
		for _, op := range ce.mayDrops {
			recordDrop(op, false)
		}
		for _, op := range ce.writes {
			if !seenWrite[op.Key()] {
				seenWrite[op.Key()] = true
				summary.writes = append(summary.writes, op)
			}
		}
		for _, op := range ce.reads {
			if !seenRead[op.Key()] {
				seenRead[op.Key()] = true
				summary.reads = append(summary.reads, op)
			}
		}
	}
	for _, oid := range calledOuterMethods {
		for _, mv := range b.methodVals[oid] {
			if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
				recordDrop(mv.recvPlace, false)
			} else if isReadOnlyOwnMethod(mv.recvType, mv.methodName) {
				if !seenRead[mv.recvPlace.Key()] {
					seenRead[mv.recvPlace.Key()] = true
					summary.reads = append(summary.reads, mv.recvPlace)
				}
			} else if !seenWrite[mv.recvPlace.Key()] {
				seenWrite[mv.recvPlace.Key()] = true
				summary.writes = append(summary.writes, mv.recvPlace)
			}
		}
	}
	// P124 / P127 / P157: Collect outer borrow/owner origins returned by `return ...`
	// or passed to `yield(...)` inside range-over-func closures.
	var yieldVar *types.Var
	if fl.Type != nil && fl.Type.Params != nil && len(fl.Type.Params.List) == 1 && len(fl.Type.Params.List[0].Names) == 1 {
		if v, ok := b.info.Defs[fl.Type.Params.List[0].Names[0]].(*types.Var); ok {
			if _, isSig := types.Unalias(v.Type()).Underlying().(*types.Signature); isSig {
				yieldVar = v
			}
		}
	}
	extractOuterOrigin := func(expr ast.Expr) (returnedOrigin, bool) {
		u := unwrapParens(expr)
		if op, ok := b.directOwnBorrowArg(u); ok {
			bk := BorrowShared
			if call, okC := u.(*ast.CallExpr); okC {
				if sel, okS := unwrapParens(call.Fun).(*ast.SelectorExpr); okS && sel.Sel.Name == "BorrowMut" {
					bk = BorrowMut
				}
			}
			return returnedOrigin{place: op, kind: bk, isBorrow: true}, true
		}
		if rp, ok := b.directOwnReborrowArg(u); ok {
			bk := b.borrowKindOfLocal(rp.Base)
			if call, okC := u.(*ast.CallExpr); okC {
				if sel, okS := unwrapParens(call.Fun).(*ast.SelectorExpr); okS {
					if sel.Sel.Name == "ReborrowMut" {
						bk = BorrowMut
					} else if sel.Sel.Name == "AsRef" || sel.Sel.Name == "Reborrow" {
						bk = BorrowShared
					}
				}
			}
			return returnedOrigin{place: rp, kind: bk, isBorrow: false}, true
		}
		if p, ok := b.placeOf(u); ok {
			if b.localHoldsBorrow(p.Base) || b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut {
				return returnedOrigin{place: p, kind: b.borrowKindOfLocal(p.Base), isBorrow: false}, true
			}
		}
		return returnedOrigin{}, false
	}
	seenRetOrig := make(map[string]bool)
	seenYieldOrig := make(map[string]bool)
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		if _, isInnerFL := n.(*ast.FuncLit); isInnerFL {
			return false
		}
		if ret, ok := n.(*ast.ReturnStmt); ok {
			for _, res := range ret.Results {
				if ro, ok := extractOuterOrigin(res); ok {
					k := ro.place.Key()
					if !seenRetOrig[k] {
						seenRetOrig[k] = true
						summary.returnedOrigins = append(summary.returnedOrigins, ro)
					}
				}
			}
		}
		if yieldVar != nil {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := unwrapParens(call.Fun).(*ast.Ident); ok && b.info.ObjectOf(id) == yieldVar {
					for _, arg := range call.Args {
						if yo, ok := extractOuterOrigin(arg); ok {
							k := yo.place.Key()
							if !seenYieldOrig[k] {
								seenYieldOrig[k] = true
								summary.yieldedOrigins = append(summary.yieldedOrigins, yo)
							}
						}
					}
				}
			}
		}
		return true
	})
	// P101: Record assignments to enclosing named result variables so `f := func() { r = x.Borrow() }; defer f()`
	// replays them at return sites.
	if len(b.namedResults) > 0 {
		namedSet := make(map[LocalID]bool, len(b.namedResults))
		for _, nr := range b.namedResults {
			namedSet[nr] = true
		}
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || as.Tok != token.ASSIGN {
				return true
			}
			for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
				if lp, ok := b.placeOf(as.Lhs[i]); ok && namedSet[lp.Base] {
					summary.namedAssigns = append(summary.namedAssigns, deferredNamedAssign{
						target: lp,
						rhs:    as.Rhs[i],
						pos:    as.Pos(),
					})
				}
			}
			return true
		})
	}
	return summary
}

// closureCapturedOwnedPlaces returns all unique KindOwned places mutated,
// dropped, or read by a closure summary (used for P102 escape checks).
func (b *builder) closureCapturedOwnedPlaces(ce closureEffectSummary) []Place {
	var out []Place
	seen := make(map[string]bool)
	add := func(p Place) {
		if int(p.Base) < 0 || int(p.Base) >= len(b.fn.Locals) || b.fn.Locals[p.Base].Kind != KindOwned {
			return
		}
		k := p.Key()
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	for _, p := range ce.writes {
		add(p)
	}
	for _, p := range ce.mustDrops {
		add(p)
	}
	for _, p := range ce.mayDrops {
		add(p)
	}
	for _, p := range ce.reads {
		add(p)
	}
	return out
}

func (b *builder) recordClosureEffect(target LocalID, summary closureEffectSummary) {
	if len(summary.mustDrops) > 0 || len(summary.mayDrops) > 0 || len(summary.ownershipIntakes) > 0 || len(summary.writes) > 0 || len(summary.reads) > 0 || len(summary.namedAssigns) > 0 || len(summary.returnedOrigins) > 0 || len(summary.yieldedOrigins) > 0 {
		b.closureEffects[target] = summary
	} else {
		delete(b.closureEffects, target)
	}
}

func mergeClosureSummaries(a, b closureEffectSummary) closureEffectSummary {
	var out closureEffectSummary
	aMust := make(map[string]bool, len(a.mustDrops))
	for _, p := range a.mustDrops {
		aMust[p.Key()] = true
	}
	bMust := make(map[string]bool, len(b.mustDrops))
	for _, p := range b.mustDrops {
		bMust[p.Key()] = true
	}
	seenMay := make(map[string]bool)
	for _, p := range a.mustDrops {
		k := p.Key()
		if bMust[k] {
			out.mustDrops = append(out.mustDrops, p)
		} else if !seenMay[k] {
			seenMay[k] = true
			out.mayDrops = append(out.mayDrops, p)
		}
	}
	for _, p := range b.mustDrops {
		k := p.Key()
		if !aMust[k] && !seenMay[k] {
			seenMay[k] = true
			out.mayDrops = append(out.mayDrops, p)
		}
	}
	for _, p := range append(append([]Place(nil), a.mayDrops...), b.mayDrops...) {
		k := p.Key()
		if !aMust[k] || !bMust[k] {
			if !seenMay[k] {
				seenMay[k] = true
				out.mayDrops = append(out.mayDrops, p)
			}
		}
	}
	seenIntake := make(map[string]bool)
	for _, p := range append(append([]Place(nil), a.ownershipIntakes...), b.ownershipIntakes...) {
		k := p.Key()
		if !seenIntake[k] {
			seenIntake[k] = true
			out.ownershipIntakes = append(out.ownershipIntakes, p)
		}
	}
	seenW := make(map[string]bool)
	for _, p := range append(append([]Place(nil), a.writes...), b.writes...) {
		k := p.Key()
		if !seenW[k] {
			seenW[k] = true
			out.writes = append(out.writes, p)
		}
	}
	seenR := make(map[string]bool)
	for _, p := range append(append([]Place(nil), a.reads...), b.reads...) {
		k := p.Key()
		if !seenR[k] {
			seenR[k] = true
			out.reads = append(out.reads, p)
		}
	}
	if len(a.capturedBorrows) > 0 || len(b.capturedBorrows) > 0 {
		out.capturedBorrows = make(map[string]bool, len(a.capturedBorrows)+len(b.capturedBorrows))
		for k := range a.capturedBorrows {
			out.capturedBorrows[k] = true
		}
		for k := range b.capturedBorrows {
			out.capturedBorrows[k] = true
		}
	}
	seenRet := make(map[string]bool)
	for _, ro := range append(append([]returnedOrigin(nil), a.returnedOrigins...), b.returnedOrigins...) {
		k := ro.place.Key()
		if !seenRet[k] {
			seenRet[k] = true
			out.returnedOrigins = append(out.returnedOrigins, ro)
		}
	}
	seenYield := make(map[string]bool)
	for _, yo := range append(append([]returnedOrigin(nil), a.yieldedOrigins...), b.yieldedOrigins...) {
		k := yo.place.Key()
		if !seenYield[k] {
			seenYield[k] = true
			out.yieldedOrigins = append(out.yieldedOrigins, yo)
		}
	}
	return out
}

func isReadOnlyOwnMethod(recvType types.Type, methodName string) bool {
	pkgPath, typeName, _ := namedTypeInfo(recvType)
	if !isOwnPkgPath(pkgPath) {
		return false
	}
	switch typeName {
	case "Own":
		return methodName == "Get" || methodName == "Borrow"
	case "Ref":
		return methodName == "Deref" || methodName == "Reborrow"
	case "Shared":
		return methodName == "Deref" || methodName == "Clone"
	}
	return false
}

// guardInnerType returns the element type T of own.Mut[T] / own.Ref[T] if t is one.
func guardInnerType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		return ptr.Elem()
	}
	if named, ok := t.(*types.Named); ok {
		pkgPath, typeName, _ := namedTypeInfo(named)
		if isOwnPkgPath(pkgPath) && (typeName == "Mut" || typeName == "Ref") && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
			return named.TypeArgs().At(0)
		}
	}
	return nil
}

// typeCanHoldGuard reports whether a storage slot of type u can store a scoped
// guard or pointer derived from guardType (P24 / P78).
func typeCanHoldGuard(u, guardType types.Type, guardInner types.Type, visited map[types.Type]bool) bool {
	if u == nil {
		return false
	}
	u = types.Unalias(u)
	if visited[u] {
		return false
	}
	visited[u] = true
	if pkgPath, typeName, _ := namedTypeInfo(u); isOwnPkgPath(pkgPath) {
		switch typeName {
		case "Ref", "Mut":
			return true
		case "Own", "Shared", "Mutex", "RWMutex":
			if named, ok := u.(*types.Named); ok && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
				return typeCanHoldGuard(named.TypeArgs().At(0), guardType, guardInner, visited)
			}
			return false
		}
	}
	switch ut := u.Underlying().(type) {
	case *types.Interface, *types.Signature, *types.TypeParam:
		return true
	case *types.Basic:
		return ut.Kind() == types.UnsafePointer
	case *types.Pointer:
		if guardInner != nil && types.Identical(types.Unalias(ut.Elem()), types.Unalias(guardInner)) {
			return true
		}
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, visited)
	case *types.Slice:
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, visited)
	case *types.Array:
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, visited)
	case *types.Map:
		return typeCanHoldGuard(ut.Key(), guardType, guardInner, visited) ||
			typeCanHoldGuard(ut.Elem(), guardType, guardInner, visited)
	case *types.Chan:
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, visited)
	case *types.Struct:
		for i := 0; i < ut.NumFields(); i++ {
			if typeCanHoldGuard(ut.Field(i).Type(), guardType, guardInner, visited) {
				return true
			}
		}
	}
	return false
}

// canRetainScopedGuard reports whether a sibling parameter or method receiver
// of type t contains mutable storage capable of retaining a scoped guard past
// unlock (P24 / P78). Plain read-only handles (own.Ref/Shared) and types that
// cannot store a guard/interface/func/guard-pointer (e.g. `[]int`, `*Service{n int}`)
// return false.
func canRetainScopedGuard(t, guardType types.Type) bool {
	return canRetainScopedGuardVisited(t, guardType, guardInnerType(guardType), make(map[types.Type]bool))
}

func canRetainScopedGuardVisited(t, guardType, guardInner types.Type, visited map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if visited[t] {
		return false
	}
	visited[t] = true
	if pkgPath, typeName, _ := namedTypeInfo(t); isOwnPkgPath(pkgPath) {
		switch typeName {
		case "Ref", "Shared":
			return false
		case "Mut", "Mutex", "RWMutex":
			if named, ok := t.(*types.Named); ok && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
				return typeCanHoldGuard(named.TypeArgs().At(0), guardType, guardInner, make(map[types.Type]bool))
			}
			return false
		case "Own":
			return false
		}
	}
	switch ut := t.Underlying().(type) {
	case *types.Pointer:
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, make(map[types.Type]bool))
	case *types.Slice:
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, make(map[types.Type]bool))
	case *types.Map:
		return typeCanHoldGuard(ut.Key(), guardType, guardInner, make(map[types.Type]bool)) ||
			typeCanHoldGuard(ut.Elem(), guardType, guardInner, make(map[types.Type]bool))
	case *types.Chan:
		return typeCanHoldGuard(ut.Elem(), guardType, guardInner, make(map[types.Type]bool))
	case *types.Interface:
		// P151_b: context.Context is a read-only cancellation/deadline interface
		// whose methods cannot store a scoped guard. Other non-empty interfaces
		// can only retain the guard if at least one method accepts a guard-capable
		// parameter (empty interface `any` can always retain).
		if pkgPath, typeName, _ := namedTypeInfo(t); pkgPath == "context" && typeName == "Context" {
			return false
		}
		if ut.NumMethods() == 0 {
			return true
		}
		for i := 0; i < ut.NumMethods(); i++ {
			if sig, ok := ut.Method(i).Type().(*types.Signature); ok && sig.Params() != nil {
				for j := 0; j < sig.Params().Len(); j++ {
					if typeCanHoldGuard(sig.Params().At(j).Type(), guardType, guardInner, make(map[types.Type]bool)) {
						return true
					}
				}
			}
		}
		return false
	case *types.Signature:
		// P151_b: A callback parameter like `func(int) int` can only retain a
		// scoped guard if one of its own parameters can accept the guard.
		if ut.Params() != nil {
			for i := 0; i < ut.Params().Len(); i++ {
				if typeCanHoldGuard(ut.Params().At(i).Type(), guardType, guardInner, make(map[types.Type]bool)) {
					return true
				}
			}
		}
		return false
	case *types.TypeParam:
		return true
	case *types.Struct:
		for i := 0; i < ut.NumFields(); i++ {
			if canRetainScopedGuardVisited(ut.Field(i).Type(), guardType, guardInner, visited) {
				return true
			}
		}
	case *types.Array:
		return canRetainScopedGuardVisited(ut.Elem(), guardType, guardInner, visited)
	}
	return false
}

func (b *builder) applyClosureArgSummary(ce closureEffectSummary, pos token.Pos) {
	// P77: Emit reads and writes BEFORE drops so valid read-then-drop and
	// write-then-drop closures do not self-conflict with E001.
	for _, p := range ce.writes {
		if ce.capturedBorrows[p.Key()] {
			continue
		}
		b.emit(&StmtWrite{Place: p, Pos: pos})
	}
	for _, p := range ce.reads {
		if ce.capturedBorrows[p.Key()] {
			continue
		}
		b.emit(&StmtRead{Place: p, Pos: pos})
	}
	allDrops := make([]Place, 0, len(ce.mustDrops)+len(ce.mayDrops))
	seenDrop := make(map[string]bool)
	for _, p := range ce.mustDrops {
		if !seenDrop[p.Key()] {
			seenDrop[p.Key()] = true
			allDrops = append(allDrops, p)
		}
	}
	for _, p := range ce.mayDrops {
		if !seenDrop[p.Key()] {
			seenDrop[p.Key()] = true
			allDrops = append(allDrops, p)
		}
	}
	if len(allDrops) > 0 {
		b.emitConditionalEffect(func() {
			for _, p := range allDrops {
				b.emit(&StmtDrop{Place: p, Explicit: true, Reason: "closure arg", Pos: pos})
			}
		})
	}
}

func (b *builder) applyClosureSummary(ce closureEffectSummary, pos token.Pos, deferred bool) {
	if deferred {
		for _, p := range ce.mustDrops {
			b.emit(&StmtDrop{
				Place:        p,
				Explicit:     true,
				Deferred:     true,
				ByRefCapture: true,
				Reason:       "defer closure()",
				Pos:          pos,
			})
		}
		for _, p := range ce.mayDrops {
			b.emit(&StmtDrop{
				Place:        p,
				Explicit:     true,
				Deferred:     true,
				ByRefCapture: true,
				Conditional:  true,
				Reason:       "defer closure()",
				Pos:          pos,
			})
		}
		return
	}
	// P77: Emit reads and writes BEFORE ownership intakes / drops so valid
	// read-then-drop and write-then-drop closures do not self-conflict with E001
	// at their call site (intra-closure use-after-drop is checked in the closure's CFG).
	for _, p := range ce.writes {
		// P22 / P59: Calling a closure that already holds a capture loan on a
		// borrow or owned place accesses it through the closure's own loan.
		if ce.capturedBorrows[p.Key()] {
			continue
		}
		b.emit(&StmtWrite{Place: p, Pos: pos})
	}
	for _, p := range ce.reads {
		if ce.capturedBorrows[p.Key()] {
			continue
		}
		b.emit(&StmtRead{Place: p, Pos: pos})
	}
	intakeSet := make(map[string]bool, len(ce.ownershipIntakes))
	for _, p := range ce.ownershipIntakes {
		intakeSet[p.Key()] = true
		b.emit(&StmtMove{Place: p, Reason: "Set()", Pos: pos})
	}
	for _, p := range ce.mustDrops {
		if intakeSet[p.Key()] {
			continue
		}
		b.emit(&StmtDrop{Place: p, Explicit: true, Reason: "closure call", Pos: pos})
	}
	var filteredMayDrops []Place
	for _, p := range ce.mayDrops {
		if !intakeSet[p.Key()] {
			filteredMayDrops = append(filteredMayDrops, p)
		}
	}
	if len(filteredMayDrops) > 0 {
		// Model conditional drops with a synthetic CFG branch so post-call uses
		// fail with E001 AND callers that rely on the closure to close a MustDrop
		// resource still get E008 along the non-dropping path.
		dropBB := b.fn.NewBlock("closure.maydrop")
		afterBB := b.fn.NewBlock("closure.after")
		b.terminate(&TermBranch{True: dropBB, False: afterBB})
		b.cur = dropBB
		for _, p := range filteredMayDrops {
			b.emit(&StmtDrop{Place: p, Explicit: true, Reason: "closure call", Pos: pos})
		}
		b.terminate(&TermGoto{Target: afterBB})
		b.cur = afterBB
	}
}

func (b *builder) lowerFuncLitInto(fl *ast.FuncLit, target *Place) {
	prevClosures := len(b.closures)
	b.buildClosureFunc(fl)
	if fl.Body == nil {
		b.emit(&StmtInit{Target: *target, Pos: fl.Pos()})
		return
	}

	var summary closureEffectSummary
	hasSummary := false
	if len(b.closures) > prevClosures {
		summary = b.summarizeClosure(fl, b.closures[prevClosures])
		hasSummary = true
		// P123: Recursive self-calling closure that drops/moves a captured outer
		// variable (`var f func(int); f = func(n int) { if n > 0 { f(n-1) }; x.Drop() }`):
		// a single call `f(2)` invokes `x.Drop()` more than once, so emit a second
		// drop inside the closure's CFG to catch double-drop at definition/call!
		if target != nil && len(target.Projections) == 0 && (len(summary.mustDrops) > 0 || len(summary.mayDrops) > 0) {
			if targetVar := b.varOfLocal(target.Base); targetVar != nil {
				callsSelf := false
				ast.Inspect(fl.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						if id, ok := unwrapParens(call.Fun).(*ast.Ident); ok && b.info.ObjectOf(id) == targetVar {
							callsSelf = true
							return false
						}
					}
					return true
				})
				if callsSelf {
					// Record an extra drop in the outer summary so calling `f(2)`
					// double-drops the captured owner.
					cfn := b.closures[prevClosures]
					if len(cfn.Blocks) > 0 {
						lastBB := cfn.Blocks[len(cfn.Blocks)-1]
						for _, dp := range append(append([]Place(nil), summary.mustDrops...), summary.mayDrops...) {
							if dv := b.varOfLocal(dp.Base); dv != nil {
								for _, cl := range cfn.Locals {
									if cl.Name == dv.Name() && cl.IsCapturedOuter {
										lastBB.Stmts = append(lastBB.Stmts, &StmtDrop{
											Place:    LocalPlace(cl.ID),
											Explicit: true,
											Reason:   "recursive closure call",
											Pos:      fl.Pos(),
										})
										break
									}
								}
							}
						}
					}
				}
			}
		}
	}

	// Collect borrow locals (Ref/Mut) captured by fl, and field-precise KindOwned
	// places captured by fl (P59 / P83).
	type ownedCapture struct {
		place Place
		kind  BorrowKind
	}
	seenRef := make(map[LocalID]bool)
	var capturedBorrows []LocalID
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if id, exists := b.vars[v]; exists && !seenRef[id] {
				loc := b.fn.Locals[id]
				if loc.Kind == KindRef || loc.Kind == KindMut {
					seenRef[id] = true
					capturedBorrows = append(capturedBorrows, id)
					b.emit(&StmtRead{Place: LocalPlace(id), Pos: ident.Pos()})
				}
			}
		}
		return true
	})

	// P59 / P83: Issue field-precise BorrowShared loans for read-only captured
	// KindOwned places (e.g. `f := func() int { return x.Get() }`) so dropping or
	// returning `f` triggers E006/E007 (P59), while mutating/dropping closures
	// (e.g. `cleanup := func() { f.Close() }` or `mutate := func() { x.Set(99) }`)
	// enforce their write/drop effects at call sites via closureEffects without
	// blocking sibling field access (P83) or idiomatic `defer cleanup()`.
	var ownedCaptures []ownedCapture
	seenOwnedCap := make(map[string]bool)
	if hasSummary {
		mutOrDrop := make(map[string]bool, len(summary.writes)+len(summary.mustDrops)+len(summary.mayDrops))
		for _, p := range summary.writes {
			mutOrDrop[p.Key()] = true
		}
		for _, p := range summary.mustDrops {
			mutOrDrop[p.Key()] = true
		}
		for _, p := range summary.mayDrops {
			mutOrDrop[p.Key()] = true
		}
		for _, p := range summary.reads {
			if int(p.Base) < 0 || int(p.Base) >= len(b.fn.Locals) || b.fn.Locals[p.Base].Kind != KindOwned {
				continue
			}
			k := p.Key()
			if mutOrDrop[k] || seenOwnedCap[k] {
				continue
			}
			seenOwnedCap[k] = true
			ownedCaptures = append(ownedCaptures, ownedCapture{place: p, kind: BorrowShared})
		}
	}

	if hasSummary && len(target.Projections) == 0 {
		if len(capturedBorrows) > 0 {
			summary.capturedBorrows = make(map[string]bool, len(capturedBorrows))
			for _, id := range capturedBorrows {
				summary.capturedBorrows[LocalPlace(id).Key()] = true
			}
		}
		b.recordClosureEffect(target.Base, summary)
	}

	if len(capturedBorrows) == 0 && len(ownedCaptures) == 0 {
		b.emit(&StmtInit{Target: *target, Pos: fl.Pos()})
		return
	}
	reborrowIdx := 0
	for _, srcID := range capturedBorrows {
		bkind := BorrowShared
		if b.fn.Locals[srcID].Kind == KindMut {
			bkind = BorrowMut
		}
		b.addReborrowMerge(target.Base, srcID, bkind, fl.Pos(), reborrowIdx > 0)
		reborrowIdx++
	}
	for _, oc := range ownedCaptures {
		tkind := KindRef
		if oc.kind == BorrowMut {
			tkind = KindMut
		}
		tmp := b.newTemp(b.fn.Locals[oc.place.Base].Type, tkind, fl.Pos())
		b.addBorrow(tmp, oc.place, oc.kind, fl.Pos())
		b.addReborrowMerge(target.Base, tmp, oc.kind, fl.Pos(), reborrowIdx > 0)
		reborrowIdx++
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
		b.checkGenericInstantiation(e, e.Pos())
		b.lowerExpr(e.Index)
		if p, ok := b.placeOf(e); ok {
			b.emit(&StmtRead{Place: p, Pos: e.Pos()})
			return
		}
		b.lowerExpr(e.X)
	case *ast.IndexListExpr:
		b.checkGenericInstantiation(e, e.Pos())
		for _, idx := range e.Indices {
			b.lowerExpr(idx)
		}
		b.lowerExpr(e.X)
	case *ast.SliceExpr:
		b.lowerExpr(e.X)
		b.lowerExpr(e.Low)
		b.lowerExpr(e.High)
		b.lowerExpr(e.Max)
	case *ast.TypeAssertExpr:
		// P21: Downcasting an interface (e.g. `i.(own.Own[T])`) to a move-only
		// owned type moves the interface place so it cannot be asserted twice.
		if taType := b.info.TypeOf(e); taType != nil {
			if tk, _, _ := classifyType(taType, b.reg); tk == KindOwned {
				if p, ok := b.placeOf(e.X); ok {
					b.emit(&StmtMove{Place: p, Reason: "moved by type assertion", Pos: e.Pos()})
					return
				}
			}
		}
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

// resolveOwnMethodSelection checks whether sel resolves to an `own.*` method —
// either directly on `own.Own/Ref/Mut/Shared/Mutex/RWMutex` or promoted through
// struct embedding (`type WrapOwn struct{ own.Own[T] }`, P113).
func resolveOwnMethodSelection(sel *types.Selection) (typeName string, embeddedFields []string, ok bool) {
	if sel == nil {
		return "", nil, false
	}
	if pkgPath, tn, _ := namedTypeInfo(sel.Recv()); isOwnPkgPath(pkgPath) {
		return tn, nil, true
	}
	fnObj, isFn := sel.Obj().(*types.Func)
	if !isFn || fnObj == nil {
		return "", nil, false
	}
	msig, isSig := fnObj.Type().(*types.Signature)
	if !isSig || msig.Recv() == nil {
		return "", nil, false
	}
	pkgPath, tn, _ := namedTypeInfo(msig.Recv().Type())
	if !isOwnPkgPath(pkgPath) {
		return "", nil, false
	}
	// Collect promoted embedded field names along sel.Index()[:len-1].
	recv := types.Unalias(sel.Recv())
	idxPath := sel.Index()
	for step := 0; step+1 < len(idxPath); step++ {
		if ptr, isPtr := recv.(*types.Pointer); isPtr {
			recv = types.Unalias(ptr.Elem())
		}
		st, isSt := recv.Underlying().(*types.Struct)
		if !isSt || idxPath[step] < 0 || idxPath[step] >= st.NumFields() {
			break
		}
		f := st.Field(idxPath[step])
		embeddedFields = append(embeddedFields, f.Name())
		recv = types.Unalias(f.Type())
	}
	return tn, embeddedFields, true
}

func (b *builder) tryLowerOwnCall(call *ast.CallExpr, targets []*Place) bool {
	// Check method calls and method expressions on own.Own[T], own.Ref[T], own.Mut[T], own.Shared[T],
	// including promoted methods on structs embedding an `own.*` type (P113).
	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok {
			if typeName, embFields, isOwn := resolveOwnMethodSelection(sel); isOwn {
				if sel.Kind() == types.MethodVal {
					if len(embFields) == 0 {
						return b.lowerOwnMethod(call, selExpr, typeName, selExpr.Sel.Name, targets)
					}
					recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X)
					if !hasRecv {
						return false
					}
					for _, ef := range embFields {
						recvPlace = recvPlace.WithField(ef)
					}
					return b.lowerOwnMethodWithRecv(call, call.Args, recvPlace, typeName, selExpr.Sel.Name, targets)
				}
				if sel.Kind() == types.MethodExpr && len(call.Args) >= 1 {
					recvPlace, hasRecv := b.argPlaceUnwrappingAddr(call.Args[0])
					if !hasRecv {
						recvPlace, hasRecv = b.resolveOrMaterializePlace(call.Args[0])
					}
					if hasRecv {
						for _, ef := range embFields {
							recvPlace = recvPlace.WithField(ef)
						}
						return b.lowerOwnMethodWithRecv(call, call.Args[1:], recvPlace, typeName, selExpr.Sel.Name, targets)
					}
				}
			}
		}
	}

	// Check bound method values on `own` types (e.g. `dropFn := x.Drop; dropFn()`).
	if p, ok := b.placeOf(call.Fun); ok && len(p.Projections) == 0 {
		if mvs, hasMV := b.methodVals[p.Base]; hasMV && len(mvs) > 0 {
			hasOwnMV := false
			for _, mv := range mvs {
				if mv.ownType != "" {
					hasOwnMV = true
					break
				}
			}
			if hasOwnMV {
				b.emit(&StmtRead{Place: p, Pos: call.Fun.Pos()})
				if len(mvs) == 1 {
					mv := mvs[0]
					// P154: Calling a bound method value on `own.Mut` (`set := m.Set;
					// set(2); set(3)`, `deref := m.Deref`, `asRef := m.AsRef`,
					// `rb := m.ReborrowMut`): `p` already holds the exclusive reborrow
					// loan on `m`, so operate through `p` instead of `m` to avoid
					// self-conflicting with `p`'s own capture loan while still
					// conflicting with any external access to `m` or `x`!
					if mv.ownType == "Mut" {
						return b.lowerOwnMethodWithRecv(call, call.Args, p, mv.ownType, mv.methodName, targets)
					}
					return b.lowerOwnMethodWithRecv(call, call.Args, mv.recvPlace, mv.ownType, mv.methodName, targets)
				}
				// P126: Branch-merged bound method values (e.g. `if cond { fn = x.Set } else { fn = y.Set }`):
				// apply writes/reads unconditionally and drops/moves conditionally across all candidates.
				for _, mv := range mvs {
					if mv.ownType == "" {
						continue
					}
					if mv.methodName == "Drop" || mv.methodName == "IntoInner" {
						mvCopy := mv
						b.emitConditionalEffect(func() {
							b.lowerOwnMethodWithRecv(call, call.Args, mvCopy.recvPlace, mvCopy.ownType, mvCopy.methodName, nil)
						})
					} else {
						recv := mv.recvPlace
						if mv.ownType == "Mut" {
							recv = p
						}
						b.lowerOwnMethodWithRecv(call, call.Args, recv, mv.ownType, mv.methodName, targets)
					}
				}
				return true
			}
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
	// P42 / P159: Immutable shared references (`own.Ref[T]`) and thread-safe
	// shared handles (`own.Shared[T]`, `own.Mutex[T]`, `own.RWMutex[T]`) are
	// copyable/shareable handles, not unsafe shallow-copy aliases.
	if pkgPath, typeName, _ := namedTypeInfo(t); isOwnPkgPath(pkgPath) {
		switch typeName {
		case "Ref", "Shared", "Mutex", "RWMutex":
			return false
		}
	}
	if ContainsRefType(t) {
		return true
	}
	kind, _, _ := classifyType(t, b.reg)
	return kind == KindOwned || kind == KindMut
}

func allTypeParamsInType(t types.Type) []*types.TypeParam {
	var out []*types.TypeParam
	seenTP := make(map[*types.TypeParam]bool)
	visited := make(map[types.Type]bool)
	var walk func(types.Type)
	walk = func(cur types.Type) {
		if cur == nil {
			return
		}
		cur = types.Unalias(cur)
		if tp, ok := cur.(*types.TypeParam); ok {
			if !seenTP[tp] {
				seenTP[tp] = true
				out = append(out, tp)
			}
			return
		}
		if visited[cur] {
			return
		}
		visited[cur] = true
		if named, ok := cur.(*types.Named); ok && named.TypeArgs() != nil {
			for i := 0; i < named.TypeArgs().Len(); i++ {
				walk(named.TypeArgs().At(i))
			}
		}
		switch u := cur.Underlying().(type) {
		case *types.Array:
			walk(u.Elem())
		case *types.Slice:
			walk(u.Elem())
		case *types.Pointer:
			walk(u.Elem())
		case *types.Chan:
			walk(u.Elem())
		case *types.Map:
			walk(u.Key())
			walk(u.Elem())
		case *types.Struct:
			for i := 0; i < u.NumFields(); i++ {
				walk(u.Field(i).Type())
			}
		}
	}
	walk(t)
	return out
}

func (b *builder) maybeEmitShallowCopy(call *ast.CallExpr, recvPlace Place, target *Place) {
	if !b.isEscapingTarget(target) {
		return
	}
	callType := b.info.TypeOf(call)
	if callType == nil {
		return
	}
	// P09 / P64: Generic Deref/Get returning any type parameter T (including
	// non-first type params in Pair[T, U] or containers like []T) requires T to
	// be value-copyable at instantiation.
	if b.treatTypeParamsOwned {
		tps := allTypeParamsInType(callType)
		if len(tps) > 0 {
			for _, tp := range tps {
				b.emit(&StmtGenericBoundError{
					Kind:      GenericValueCopyRequired,
					FuncName:  b.fn.Name,
					TypeParam: tp.Obj().Name(),
					TypeArg:   tp.Obj().Name(),
					Pos:       call.Pos(),
				})
			}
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
	// P135_b: Direct own.* method calls on `m.Ptr()` where `m` is `own.Mut[own.Mut[T]]`
	// or `own.Mut[own.Own[T]]` (e.g. `mm.Ptr().ReborrowMut()`, `mo.Ptr().Borrow()`,
	// `mo.Ptr().BorrowMut()`, `mo.Ptr().IntoInner()`).
	if mp, ok := b.mutPtrCallPlace(selExpr.X); ok {
		var firstTarget *Place
		if len(targets) > 0 {
			firstTarget = targets[0]
		}
		switch typeName {
		case "Mut":
			return b.lowerOwnMethodWithRecv(call, call.Args, mp, typeName, methodName, targets)
		case "Own":
			derefPlace := mp.WithDeref()
			switch methodName {
			case "Borrow", "BorrowMut":
				bkind := BorrowShared
				tkind := KindRef
				if methodName == "BorrowMut" {
					bkind = BorrowMut
					tkind = KindMut
				}
				tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), tkind, call.Pos())
				b.addBorrow(tgt, derefPlace, bkind, call.Pos())
				b.emit(&StmtReborrow{
					LoanID: -1,
					Target: tgt,
					Source: mp.Base,
					Kind:   bkind,
					Merge:  true,
					Pos:    call.Pos(),
				})
				return true
			case "IntoInner", "Drop":
				return b.lowerOwnMethodWithRecv(call, call.Args, derefPlace, typeName, methodName, targets)
			}
			return b.lowerOwnMethodWithRecv(call, call.Args, derefPlace, typeName, methodName, targets)
		}
	}
	recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X)
	if !hasRecv {
		return false
	}
	return b.lowerOwnMethodWithRecv(call, call.Args, recvPlace, typeName, methodName, targets)
}

// mutPtrCallPlace matches `m.Ptr()` where `m` is an `own.Mut[T]` place,
// returning `placeOf(m)` (P135 / P135_b / P164).
func (b *builder) mutPtrCallPlace(expr ast.Expr) (Place, bool) {
	call, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return Place{}, false
	}
	selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok || selExpr.Sel.Name != "Ptr" {
		return Place{}, false
	}
	sel, ok := b.info.Selections[selExpr]
	if !ok || sel.Kind() != types.MethodVal {
		return Place{}, false
	}
	ownType, _, isOwn := resolveOwnMethodSelection(sel)
	if !isOwn || ownType != "Mut" {
		return Place{}, false
	}
	return b.placeOf(selExpr.X)
}

// mutPtrRootPlace checks if expr is rooted at an `m.Ptr()` call (through field
// selectors, index expressions, or derefs, e.g. `m.Ptr().A`), returning `m`.
func (b *builder) mutPtrRootPlace(expr ast.Expr) (Place, bool) {
	cur := unwrapParens(expr)
	for cur != nil {
		if mp, ok := b.mutPtrCallPlace(cur); ok {
			return mp, true
		}
		switch e := cur.(type) {
		case *ast.SelectorExpr:
			cur = unwrapParens(e.X)
		case *ast.IndexExpr:
			cur = unwrapParens(e.X)
		case *ast.StarExpr:
			cur = unwrapParens(e.X)
		default:
			return Place{}, false
		}
	}
	return Place{}, false
}

// mutPtrDerefPlace matches `*m.Ptr()` where `m` is an `own.Mut[T]` place,
// returning `placeOf(m)` so self-append `*ms.Ptr() = append(*ms.Ptr(), ...)`
// can recognize an in-place slice header update without false E011 (P90).
func (b *builder) mutPtrDerefPlace(expr ast.Expr) (Place, bool) {
	star, ok := unwrapParens(expr).(*ast.StarExpr)
	if !ok {
		return Place{}, false
	}
	return b.mutPtrCallPlace(star.X)
}

// emitDerefInnerTransfer propagates inner borrow origins from a wrapper
// (`Own[Ref[T]].Get()`, `Mut[Ref[T]].Deref()`, `Shared[Ref[T]].Deref()`,
// `Ref[Ref[T]].Deref()`, `own.Clone(...)`) into target without tying target
// to a loan on the wrapper itself (P46 / P93).
func (b *builder) emitDerefInnerTransfer(target *Place, src Place, callType types.Type, pos token.Pos) bool {
	if target == nil {
		return false
	}
	k, _, _ := classifyType(callType, b.reg)
	canCarryBorrow := k == KindRef || k == KindMut || typeContainsBorrow(callType, b.reg) || isInterfaceType(callType)
	if !canCarryBorrow {
		return false
	}
	if k == KindRef || k == KindMut || b.localHoldsBorrow(src.Base) {
		if (k == KindRef || k == KindMut) && b.fn.Locals[target.Base].Kind == KindCopy {
			b.fn.Locals[target.Base].Kind = k
		}
		b.emit(&StmtReborrow{
			LoanID:     -1,
			Target:     target.Base,
			Source:     src.Base,
			Kind:       BorrowShared,
			DerefInner: true,
			Pos:        pos,
		})
		return true
	}
	return false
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
			if firstTarget != nil && !b.emitDerefInnerTransfer(firstTarget, recvPlace, b.info.TypeOf(call), call.Pos()) {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Set":
			if len(args) > 0 {
				// P96: Propagate borrow origins into `recvPlace` when setting a
				// borrow-bearing value (e.g. `o.Set(x.Borrow())`).
				if bp, bk, hasBorrow := b.resolveBorrowArg(args[0]); hasBorrow {
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: recvPlace.Base,
						Source: bp.Base,
						Kind:   bk,
						Merge:  len(recvPlace.Projections) > 0,
						Pos:    args[0].Pos(),
					})
					if bk == BorrowMut || b.fn.Locals[bp.Base].Kind == KindOwned {
						b.emit(&StmtMove{Place: bp, Reason: "Set()", Pos: args[0].Pos()})
					} else {
						b.emit(&StmtRead{Place: bp, Pos: args[0].Pos()})
					}
				} else {
					b.lowerOwnershipIntakeArg(args[0], "Set()")
				}
			}
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			return true
		case "Replace":
			// P96: Capture the outgoing inner borrow (if any) BEFORE replacing
			// recvPlace's borrow origins with the incoming argument's origins.
			transferredOut := false
			if firstTarget != nil {
				transferredOut = b.emitDerefInnerTransfer(firstTarget, recvPlace, b.info.TypeOf(call), call.Pos())
			}
			if len(args) > 0 {
				if bp, bk, hasBorrow := b.resolveBorrowArg(args[0]); hasBorrow {
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: recvPlace.Base,
						Source: bp.Base,
						Kind:   bk,
						Merge:  len(recvPlace.Projections) > 0,
						Pos:    args[0].Pos(),
					})
					if bk == BorrowMut || b.fn.Locals[bp.Base].Kind == KindOwned {
						b.emit(&StmtMove{Place: bp, Reason: "Replace()", Pos: args[0].Pos()})
					} else {
						b.emit(&StmtRead{Place: bp, Pos: args[0].Pos()})
					}
				} else {
					b.lowerOwnershipIntakeArg(args[0], "Replace()")
				}
			}
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			if firstTarget != nil && !transferredOut {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "IntoInner":
			// P28: Preserve any borrow origin wrapped inside Own (e.g. `own.New(x.BorrowMut()).IntoInner()`).
			if firstTarget != nil && b.localHoldsBorrow(recvPlace.Base) {
				b.emit(&StmtAssign{Target: *firstTarget, Source: recvPlace, IsMove: true, Pos: call.Pos()})
			} else {
				b.emit(&StmtMove{Place: recvPlace, Reason: "IntoInner()", Pos: call.Pos()})
				if firstTarget != nil {
					b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
				}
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
				callType := b.info.TypeOf(call)
				if !b.emitDerefInnerTransfer(firstTarget, recvPlace, callType, call.Pos()) {
					// P60: When materializing `r.Deref()` into a temp for an inline
					// method call (`x.Borrow().Deref().Mutate()`), keep KindRef on
					// ref-bearing structs so unannotated value-receiver methods fail E004.
					if b.fn.Locals[firstTarget.Base].IsTemp && b.fn.Locals[firstTarget.Base].Kind == KindCopy && ContainsRefType(callType) {
						b.fn.Locals[firstTarget.Base].Kind = KindRef
						b.fn.Locals[firstTarget.Base].IsContainer = false
					}
					b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
				}
			}
			return true
		case "Reborrow":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindRef, call.Pos())
			b.addReborrowFields(tgt, recvPlace.Base, placeFieldPath(recvPlace), BorrowShared, call.Pos())
			return true
		}

	case "Mut":
		switch methodName {
		case "Deref":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
			if firstTarget != nil && !b.emitDerefInnerTransfer(firstTarget, recvPlace, b.info.TypeOf(call), call.Pos()) {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Set":
			if len(args) > 0 {
				// P132: Reject storing a closure capturing a local borrow or owned
				// local into a Mutex/RWMutex guard via `g.Set(func() { ... })`.
				if b.inMutexLock {
					b.checkGlobalClosureOrMethodEscape(args[0], args[0].Pos())
				}
				// P48 / P95 / P96: Reject storing a local borrow into a Mutex/RWMutex
				// guard or a mutable out-parameter (`dst.Set(local.Borrow())`), and
				// propagate borrow origins through `m` into `m`'s borrowed owner.
				if bp, bk, hasBorrow := b.resolveBorrowArg(args[0]); hasBorrow {
					if b.inMutexLock {
						b.emit(&StmtSpawn{Captured: []Place{bp}, EscapeCallee: "Mutex.Set()", Pos: args[0].Pos()})
					}
					b.emit(&StmtReborrow{
						LoanID:       -1,
						Target:       recvPlace.Base,
						Source:       bp.Base,
						Kind:         bk,
						Merge:        true,
						WriteThrough: true,
						Pos:          args[0].Pos(),
					})
					if bk == BorrowMut || b.fn.Locals[bp.Base].Kind == KindOwned {
						b.emit(&StmtMove{Place: bp, Reason: "Set()", Pos: args[0].Pos()})
					} else {
						b.emit(&StmtRead{Place: bp, Pos: args[0].Pos()})
					}
				} else {
					b.lowerOwnershipIntakeArg(args[0], "Set()")
				}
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
			b.addReborrowFields(tgt, recvPlace.Base, placeFieldPath(recvPlace), BorrowShared, call.Pos())
			return true
		case "ReborrowMut":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindMut, call.Pos())
			b.addReborrowFields(tgt, recvPlace.Base, placeFieldPath(recvPlace), BorrowMut, call.Pos())
			return true
		}

	case "Shared":
		switch methodName {
		case "Clone":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			if firstTarget != nil {
				// P29: Propagate borrow origins across Shared.Clone() when the
				// receiver wraps a borrowed value (e.g. `own.NewShared(x.Borrow()).Clone()`).
				if b.localHoldsBorrow(recvPlace.Base) {
					b.addReborrow(firstTarget.Base, recvPlace.Base, b.borrowKindOfLocal(recvPlace.Base), call.Pos())
				} else {
					b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
				}
			}
			return true
		case "Deref":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
			if firstTarget != nil {
				callType := b.info.TypeOf(call)
				if !b.emitDerefInnerTransfer(firstTarget, recvPlace, callType, call.Pos()) {
					if b.fn.Locals[firstTarget.Base].IsTemp && b.fn.Locals[firstTarget.Base].Kind == KindCopy && ContainsRefType(callType) {
						b.fn.Locals[firstTarget.Base].Kind = KindRef
						b.fn.Locals[firstTarget.Base].IsContainer = false
					}
					b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
				}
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
		// P128: Top-level functions passed to WithLock/WithRLock cannot be
		// statically verified not to return the guard (directly or wrapped in
		// an error/interface/struct) whenever the return type can carry a ref/borrow.
		retType := b.info.TypeOf(call)
		if !isTopLevelFunc || ContainsRefType(retType) || TypeCanHoldBorrow(retType) {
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
	if b.borrowCarriers[id] {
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
		if argKind == KindRef || argKind == KindMut || (b.localHoldsBorrow(p.Base) && (len(p.Projections) == 0 || TypeCanHoldBorrow(b.info.TypeOf(u)))) {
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
	// Handle explicit interface/type conversions like `any(x.BorrowMut())` and
	// inline ownership wrappers like `own.New(x.Borrow())` / `own.NewShared(x.Borrow())` (P142).
	if call, ok := u.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if tv, ok := b.info.Types[call.Fun]; ok && tv.IsType() {
			return b.resolveBorrowArg(call.Args[0])
		}
		if fnObj, _ := b.calleeFunc(call.Fun); fnObj != nil && fnObj.Pkg() != nil && isOwnPkgPath(fnObj.Pkg().Path()) && (fnObj.Name() == "New" || fnObj.Name() == "NewShared") {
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
		// P28 / P98 / P137: Preserve borrow origins when wrapping a borrowed value
		// inside own.New (including inline composite literals with multiple refs
		// and owned fields like `own.New(MixTwoRefsOwn{R1: a.Borrow(), R2: b.Borrow(), O: z})`).
		attachedBorrow := false
		for _, arg := range call.Args {
			if lit, isLit := unwrapParens(arg).(*ast.CompositeLit); isLit {
				tmp := b.newTemp(b.info.TypeOf(lit), KindCopy, arg.Pos())
				tp := LocalPlace(tmp)
				b.lowerCompositeLitInto(lit, &tp)
				if b.localHoldsBorrow(tmp) || b.fn.Locals[tmp].Kind == KindRef || b.fn.Locals[tmp].Kind == KindMut {
					tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindOwned, call.Pos())
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: tgt,
						Source: tmp,
						Kind:   b.borrowKindOfLocal(tmp),
						Merge:  attachedBorrow,
						Pos:    arg.Pos(),
					})
					attachedBorrow = true
				}
				continue
			}
			if p, bk, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
				tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindOwned, call.Pos())
				isMove := bk == BorrowMut || b.fn.Locals[p.Base].Kind == KindOwned
				if isMove {
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: tgt,
						Source: p.Base,
						Kind:   bk,
						Merge:  attachedBorrow,
						Pos:    arg.Pos(),
					})
					b.emit(&StmtMove{Place: p, Reason: "own.New()", Pos: arg.Pos()})
				} else {
					b.addReborrowMerge(tgt, p.Base, bk, arg.Pos(), attachedBorrow)
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
				attachedBorrow = true
				continue
			}
			b.lowerOwnershipIntakeArg(arg, "own.New()")
		}
		if !attachedBorrow && firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "NewShared":
		// P05 / P98 / P132 / P137: Preserve borrow origins when wrapping a borrowed value
		// inside own.Shared (including inline composite literals and closures capturing borrows).
		attachedBorrow := false
		for _, arg := range call.Args {
			if fl, isFL := unwrapParens(arg).(*ast.FuncLit); isFL && fl.Body != nil {
				tmp := b.newTemp(b.info.TypeOf(fl), KindCopy, arg.Pos())
				tp := LocalPlace(tmp)
				b.lowerFuncLitInto(fl, &tp)
				if b.localHoldsBorrow(tmp) {
					tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindShared, call.Pos())
					b.addReborrowMerge(tgt, tmp, b.borrowKindOfLocal(tmp), arg.Pos(), attachedBorrow)
					attachedBorrow = true
				}
				continue
			}
			if lit, isLit := unwrapParens(arg).(*ast.CompositeLit); isLit {
				tmp := b.newTemp(b.info.TypeOf(lit), KindCopy, arg.Pos())
				tp := LocalPlace(tmp)
				b.lowerCompositeLitInto(lit, &tp)
				if b.localHoldsBorrow(tmp) || b.fn.Locals[tmp].Kind == KindRef || b.fn.Locals[tmp].Kind == KindMut {
					tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindShared, call.Pos())
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: tgt,
						Source: tmp,
						Kind:   b.borrowKindOfLocal(tmp),
						Merge:  attachedBorrow,
						Pos:    arg.Pos(),
					})
					attachedBorrow = true
				}
				continue
			}
			if p, bk, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
				tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindShared, call.Pos())
				isMove := bk == BorrowMut || b.fn.Locals[p.Base].Kind == KindOwned
				if isMove {
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: tgt,
						Source: p.Base,
						Kind:   bk,
						Merge:  attachedBorrow,
						Pos:    arg.Pos(),
					})
					b.emit(&StmtMove{Place: p, Reason: "own.NewShared()", Pos: arg.Pos()})
				} else {
					b.addReborrowMerge(tgt, p.Base, bk, arg.Pos(), attachedBorrow)
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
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
			b.emitGenericStaticForExpr(arg, reason, arg.Pos())
			// P132: Reject storing a closure capturing local borrows or local owned
			// values into a Mutex/RWMutex (`own.NewMutex(func() int { return r.Deref() })`).
			b.checkGlobalClosureOrMethodEscape(arg, arg.Pos())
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
		}
		if len(call.Args) >= 2 {
			if isNilExpr(call.Args[1], b.info) {
				innerType := ownInnerType(b.info.TypeOf(call))
				if b.treatTypeParamsOwned {
					for _, tp := range allTypeParamsInType(innerType) {
						b.emit(&StmtGenericBoundError{
							Kind:      GenericValueCopyRequired,
							FuncName:  "own.Clone",
							TypeParam: tp.Obj().Name(),
							TypeArg:   tp.Obj().Name(),
							Pos:       call.Pos(),
						})
					}
				}
				if b.isNonCopyableValueType(innerType) {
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
			} else if fl, ok := unwrapParens(call.Args[1]).(*ast.FuncLit); ok {
				// P45 / P109: Validate non-nil own.Clone callbacks as read-only scoped
				// clone callbacks so they cannot return an alias of their parameter or
				// mutate borrowed storage, while allowing by-value struct field updates
				// (`d.Tags = slices.Clone(d.Tags); return d`).
				prevClosures := len(b.closures)
				b.buildCloneCallback(fl)
				if len(b.closures) > prevClosures {
					summary := b.summarizeClosure(fl, b.closures[prevClosures])
					b.applyClosureSummary(summary, call.Pos(), false)
				}
			} else {
				// ev_p45: Reject arbitrary unverified function values passed to
				// `own.Clone(r, idSlice)` on non-copyable inner types (except
				// known-safe independent stdlib cloners like `slices.Clone`/`maps.Clone`).
				innerType := ownInnerType(b.info.TypeOf(call))
				fnObj, _ := b.calleeFunc(call.Args[1])
				if b.isNonCopyableValueType(innerType) && !isIndependentStdlibClone(fnObj, innerType) {
					place := srcPlace
					if !hasSrc && firstTarget != nil {
						place = *firstTarget
					}
					b.emit(&StmtRawPtrEscape{Place: place, Pos: call.Args[1].Pos()})
				}
				b.lowerExpr(call.Args[1])
			}
		}
		if hasSrc {
			b.emit(&StmtRead{Place: srcPlace, Pos: call.Args[0].Pos()})
		}
		if firstTarget != nil {
			innerType := ownInnerType(b.info.TypeOf(call))
			transferred := false
			if hasSrc && (b.localHoldsBorrow(srcPlace.Base) || func() bool {
				k, _, _ := classifyType(innerType, b.reg)
				return k == KindRef
			}()) {
				transferred = b.emitDerefInnerTransfer(firstTarget, srcPlace, innerType, call.Pos())
			}
			// P108: Emit StmtInit whenever emitDerefInnerTransfer returns false
			// so `y = own.Clone(...)` reinitializes a dropped/moved variable.
			if !transferred {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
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
		var withSummary closureEffectSummary
		for i := 1; i < len(call.Args); i++ {
			if i == 1 {
				if fl, ok := unwrapParens(call.Args[i]).(*ast.FuncLit); ok {
					isInlineLit = true
					prevClosures := len(b.closures)
					returnedScoped = b.buildClosureFuncWithOpts(fl, true, true, false)
					if len(b.closures) > prevClosures {
						withSummary = b.summarizeClosure(fl, b.closures[prevClosures])
						b.applyClosureSummary(withSummary, call.Pos(), false)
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
			// P124 / P156: Propagate outer borrow/owner origins returned by the
			// `own.With` callback (e.g. `return ry` or `return y.Borrow()`) onto target.
			if len(withSummary.returnedOrigins) > 0 {
				for idx, ro := range withSummary.returnedOrigins {
					if ro.isBorrow {
						b.addBorrow(firstTarget.Base, ro.place, ro.kind, call.Pos())
					} else {
						b.addReborrowMerge(firstTarget.Base, ro.place.Base, ro.kind, call.Pos(), idx > 0)
					}
				}
			} else {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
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
		var withMutSummary closureEffectSummary
		for i := 1; i < len(call.Args); i++ {
			if i == 1 {
				if fl, ok := unwrapParens(call.Args[i]).(*ast.FuncLit); ok {
					isInlineLit = true
					prevClosures := len(b.closures)
					returnedScoped = b.buildClosureFuncWithOpts(fl, false, true, false)
					if len(b.closures) > prevClosures {
						withMutSummary = b.summarizeClosure(fl, b.closures[prevClosures])
						b.applyClosureSummary(withMutSummary, call.Pos(), false)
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
			if len(withMutSummary.returnedOrigins) > 0 {
				for idx, ro := range withMutSummary.returnedOrigins {
					if ro.isBorrow {
						b.addBorrow(firstTarget.Base, ro.place, ro.kind, call.Pos())
					} else {
						b.addReborrowMerge(firstTarget.Base, ro.place.Base, ro.kind, call.Pos(), idx > 0)
					}
				}
			} else {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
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
		var fields []string
		if len(call.Args) >= 2 {
			fields = b.extractProjectedFields(call.Args[1])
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
			// If arg0 is a direct `x.Borrow()` / `x.BorrowMut()` or `m.ReborrowMut()` /
			// `m.AsRef()` / `r.Reborrow()` and we extracted a field path, emit a direct
			// field-projected borrow/reborrow on `x.In.A` or `h.m.X` so disjoint
			// fields do not conflict (P23 / P38 / P84).
			if len(fields) > 0 {
				if ownerPlace, ok := b.directOwnBorrowArg(call.Args[0]); ok {
					for _, f := range fields {
						ownerPlace = ownerPlace.WithField(f)
					}
					b.addBorrow(tgt, ownerPlace, kind, call.Pos())
					// P133: Propagate inner borrow origins stored inside `ownerPlace.Base`
					// (e.g. `x := own.New(PairRef{R: y.Borrow()}); BorrowField(x.Borrow(), &p.R)`).
					if b.localHoldsBorrow(ownerPlace.Base) {
						b.emit(&StmtReborrow{
							LoanID: -1,
							Target: tgt,
							Source: ownerPlace.Base,
							Kind:   b.borrowKindOfLocal(ownerPlace.Base),
							Merge:  true,
							Pos:    call.Pos(),
						})
					}
					return true
				}
				if refPlace, ok := b.directOwnReborrowArg(call.Args[0]); ok {
					baseFields := placeFieldPath(refPlace)
					if len(refPlace.Projections) == 0 || len(baseFields) > 0 {
						combined := append(append([]string(nil), baseFields...), fields...)
						b.addReborrowFields(tgt, refPlace.Base, combined, kind, call.Pos())
						return true
					}
				}
			}
			srcPlace, ok := b.resolveOrMaterializePlace(call.Args[0])
			if ok {
				if b.fn.Locals[srcPlace.Base].Kind == KindOwned && len(fields) > 0 {
					for _, f := range fields {
						srcPlace = srcPlace.WithField(f)
					}
					b.addBorrow(tgt, srcPlace, kind, call.Pos())
					if b.localHoldsBorrow(srcPlace.Base) {
						b.emit(&StmtReborrow{
							LoanID: -1,
							Target: tgt,
							Source: srcPlace.Base,
							Kind:   b.borrowKindOfLocal(srcPlace.Base),
							Merge:  true,
							Pos:    call.Pos(),
						})
					}
				} else if len(fields) > 0 {
					baseFields := placeFieldPath(srcPlace)
					if len(srcPlace.Projections) == 0 || len(baseFields) > 0 {
						combined := append(append([]string(nil), baseFields...), fields...)
						b.addReborrowFields(tgt, srcPlace.Base, combined, kind, call.Pos())
					} else {
						b.addReborrow(tgt, srcPlace.Base, kind, call.Pos())
					}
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
				// P163: Preserve field path on projected Ref handles (`own.BorrowSlice(h.R, 0, 1)`)
				// so sibling fields like `h.M` remain independently mutable.
				b.addReborrowFields(tgt, srcPlace.Base, placeFieldPath(srcPlace), BorrowShared, call.Pos())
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
	if p, ok := b.placeOf(selExpr.X); ok {
		// P136: Lower index subexpressions inside `xs[idx.Get()].BorrowMut()`.
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(selExpr.X)
		}
		return p, true
	}
	return Place{}, false
}

// directOwnReborrowArg checks if expr is `m.ReborrowMut()`, `m.AsRef()`, or
// `r.Reborrow()` on an own.Mut[T] / own.Ref[T] place `m`, returning `placeOf(m)`
// without creating an intermediate whole-struct reborrow loan (P23).
func (b *builder) directOwnReborrowArg(expr ast.Expr) (Place, bool) {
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
	if !isOwnPkgPath(pkgPath) {
		return Place{}, false
	}
	switch typeName {
	case "Mut":
		if selExpr.Sel.Name != "ReborrowMut" && selExpr.Sel.Name != "AsRef" {
			return Place{}, false
		}
	case "Ref":
		if selExpr.Sel.Name != "Reborrow" {
			return Place{}, false
		}
	default:
		return Place{}, false
	}
	return b.placeOf(selExpr.X)
}

// extractProjectedFields inspects a projection closure of the form
// `func(s *T) *F { return &s.Field }` or `func(s *T) *F { return &s.In.A }`
// and returns the field chain (e.g. ["In", "A"]), or nil if unrecognized or
// indirected through any pointer field.
// P13/P38: Requires an explicit address-of `&s.A.B` through value-typed nested
// structs only so pointer-valued fields (`return s.A` or `&s.Ptr.A`) are NOT
// treated as disjoint pointees.
func (b *builder) extractProjectedFields(expr ast.Expr) []string {
	fl, ok := unwrapParens(expr).(*ast.FuncLit)
	if !ok || fl.Type.Params == nil || len(fl.Type.Params.List) == 0 || fl.Body == nil || len(fl.Body.List) != 1 {
		return nil
	}
	paramNames := fl.Type.Params.List[0].Names
	if len(paramNames) == 0 || paramNames[0].Name == "_" {
		return nil
	}
	paramName := paramNames[0].Name
	ret, ok := fl.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return nil
	}
	res := unwrapParens(ret.Results[0])
	unary, ok := res.(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return nil
	}
	var revFields []string
	cur := unwrapParens(unary.X)
	for {
		sel, ok := cur.(*ast.SelectorExpr)
		if !ok {
			return nil
		}
		// P53 / P13: Expand promoted embedded fields (e.g. `&p.A` -> `["PlainInner", "A"]`)
		// and reject fields promoted through embedded pointers.
		stepFields := []string{sel.Sel.Name}
		if b.info != nil {
			if selection, ok := b.info.Selections[sel]; ok && selection.Kind() == types.FieldVal {
				expanded, throughPtr := expandFieldPath(selection)
				if throughPtr {
					return nil
				}
				if len(expanded) > 0 {
					stepFields = expanded
				}
			}
		}
		for i := len(stepFields) - 1; i >= 0; i-- {
			revFields = append(revFields, stepFields[i])
		}
		base := unwrapParens(sel.X)
		// P163: Handle explicit dereference `&(*p).A` in BorrowField/BorrowFieldMut.
		if star, isStar := base.(*ast.StarExpr); isStar {
			base = unwrapParens(star.X)
		}
		if ident, isIdent := base.(*ast.Ident); isIdent && ident.Name == paramName {
			break
		}
		// Intermediate step must NOT traverse a pointer field (preserves P13).
		if b.info != nil {
			if bt := b.info.TypeOf(base); bt != nil {
				if _, isPtr := types.Unalias(bt).(*types.Pointer); isPtr {
					return nil
				}
			}
		}
		cur = base
	}
	fields := make([]string, len(revFields))
	for i := range revFields {
		fields[i] = revFields[len(revFields)-1-i]
	}
	return fields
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
				// P79: For `&v` on a plain KindCopy value (e.g. `own.New(&v)` or
				// `own.NewShared(&v)`), borrow `v` as shared so mutating `v` while
				// aliased fails E004 without falsely moving `v` before borrowing it.
				if b.fn.Locals[p.Base].Kind == KindCopy {
					etmp := b.newTemp(b.info.TypeOf(arg), KindRef, arg.Pos())
					b.addBorrow(etmp, p, BorrowShared, arg.Pos())
					b.escapedBorrows = append(b.escapedBorrows, etmp)
				} else {
					b.emit(&StmtMove{Place: p, Reason: reason, Pos: arg.Pos()})
				}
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
			if mvs, hasMV := b.methodVals[p.Base]; hasMV && len(mvs) == 1 {
				mv := mvs[0]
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
		// P129_c: Reject passing a scoped guard/pointer into a schema call
		// (e.g. `maps.Copy(dst, map[int]own.Mut[int]{0: g})`) that has a mutable
		// sibling parameter capable of retaining it into an outer/local container.
		if b.scopedParam >= 0 && b.exprCarriesScopedRef(arg) {
			guardT := b.fn.Locals[b.scopedParam].Type
			for j, other := range callArgs {
				if j == i {
					continue
				}
				otherPS := paramSpecAt(spec.Params, j)
				if otherPS.Mode == schema.ModeMut {
					canRetain := canRetainScopedGuard(b.info.TypeOf(other), guardT) || canRetainScopedGuard(b.info.TypeOf(other), b.info.TypeOf(arg))
					if b.isOuterWriteTarget(other) && canRetain {
						b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
						break
					} else if hasArgPlace[j] && canRetain {
						if b.scopedAliases == nil {
							b.scopedAliases = make(map[LocalID]bool)
						}
						b.scopedAliases[argPlaces[j].Base] = true
					}
				}
			}
		}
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
			// P131_b: Reject passing a read-only place/alias (e.g. `box.S = *p;
			// slices.Sort(box.S)`) to a schema `mut` parameter.
			if b.isReadOnlyPlace(p) || (b.readOnlyAliases[p.Base] && p.Base != b.scopedParam) {
				b.emitReadOnlyPlaceWrite(arg.Pos())
			}
			if !retBorrowsParam[i] {
				b.emit(&StmtWrite{Place: p, Pos: arg.Pos()})
			}
			borrowSlots = append(borrowSlots, schemaBorrowSlot{place: p, typ: b.info.TypeOf(arg), kind: BorrowMut, pos: arg.Pos()})
			hasMutSlot = true
			if !retBorrowsParam[i] && !b.inDeferCall && (b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut) {
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
			}
		case schema.ModeRef:
			if !retBorrowsParam[i] {
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
			}
			borrowSlots = append(borrowSlots, schemaBorrowSlot{place: p, typ: b.info.TypeOf(arg), kind: BorrowShared, pos: arg.Pos()})
			if !retBorrowsParam[i] && !b.inDeferCall && (b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut) {
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
			}
		default:
			if b.fn.Locals[p.Base].Kind == KindMut {
				tmp := b.newTemp(b.info.TypeOf(arg), KindMut, arg.Pos())
				b.addBorrow(tmp, p, BorrowMut, arg.Pos())
				deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
				if !b.inDeferCall {
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
				}
			} else if b.fn.Locals[p.Base].Kind == KindRef {
				if !b.inDeferCall {
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
				}
			} else {
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
			}
		}
	}

	// Phase 4: When a schema call borrows multiple slots (with at least one
	// mutable borrow), keep all slot loans simultaneously live through the call
	// so aliasing arguments (e.g. Dual(buf, buf) with params=["mut","mut"] or
	// ReadWrite(buf, buf) with ["ref","mut"]) fail with E003.
	// P141_b / P168: In a deferred schema call with a mutable borrow (even a
	// single slot like `defer mutOne(m)`), materialize a defer-scoped borrow
	// temp so `m` remains mutably borrowed until function exit without
	// self-conflicting via deferredBaseReads.
	if hasMutSlot && (len(borrowSlots) >= 2 || (b.inDeferCall && len(borrowSlots) >= 1)) {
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
			bindBorrowToTarget := func(src Place, bk BorrowKind) {
				if len(target.Projections) == 0 {
					b.emitBorrowOrReborrow(target.Base, src, bk, call.Pos())
					return
				}
				// P144: Assigning a schema-returned borrow into a projected field
				// (e.g. `p.A = b1.Bytes(); p.B = b2.Bytes()`) must MERGE origins
				// into `p` rather than overwriting `p`'s previous field origins.
				tmpKind := KindRef
				if bk == BorrowMut {
					tmpKind = KindMut
				}
				tmp := b.newTemp(nil, tmpKind, call.Pos())
				b.emitBorrowOrReborrow(tmp, src, bk, call.Pos())
				b.emit(&StmtReborrow{
					LoanID:       -1,
					Target:       target.Base,
					Source:       tmp,
					Kind:         bk,
					Merge:        true,
					WriteThrough: true,
					Pos:          call.Pos(),
				})
				b.emit(&StmtInit{Target: *target, Pos: call.Pos()})
			}
			if retSpec.BorrowsFrom == "receiver" && isMethod && hasRecv {
				if retSpec.Mode == schema.ModeOwned && spec.Receiver == schema.ModeMut {
					bkind = BorrowMut
				}
				bindBorrowToTarget(recvPlace, bkind)
				continue
			}
			if strings.HasPrefix(retSpec.BorrowsFrom, "param:") {
				if idx, err := strconv.Atoi(strings.TrimPrefix(retSpec.BorrowsFrom, "param:")); err == nil && idx < len(callArgs) && hasArgPlace[idx] {
					if retSpec.Mode == schema.ModeOwned && paramSpecAt(spec.Params, idx).Mode == schema.ModeMut {
						bkind = BorrowMut
					}
					bindBorrowToTarget(argPlaces[idx], bkind)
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
	if isPanic {
		for _, arg := range call.Args {
			b.emitGenericStaticForExpr(arg, "panic", arg.Pos())
			if b.scopedParam >= 0 && b.exprCarriesScopedRef(arg) {
				// P03: A panic payload escapes deferred Unlock / borrow scope via recover().
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
			} else if b.checkGlobalClosureOrMethodEscape(arg, arg.Pos()) {
				// P142_b: Reject panicking with a closure/method capturing a local borrow.
			} else if p, _, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
				// P55 / P142: Reject panicking with a local borrow (`panic(x.Borrow())`
				// or `panic(own.NewShared(x.Borrow()))`).
				b.emit(&StmtSpawn{Captured: []Place{p}, EscapeCallee: "panic()", Pos: arg.Pos()})
			}
		}
	}
	if builtinName == "append" && len(call.Args) >= 1 {
		type appendBorrow struct {
			local LocalID
			place Place
			kind  BorrowKind
			move  bool
			pos   token.Pos
		}
		var borrows []appendBorrow
		var baseSliceLocal LocalID = -1

		sameTargetAsBase := false
		if slicePlace, ok := b.placeOf(call.Args[0]); ok {
			baseSliceLocal = slicePlace.Base
			if len(targets) > 0 && targets[0] != nil && targets[0].Key() == slicePlace.Key() {
				sameTargetAsBase = true
			}
			baseKind := b.fn.Locals[slicePlace.Base].Kind
			if len(slicePlace.Projections) > 0 {
				baseKind, _, _ = b.classifyTypeForBuilder(b.info.TypeOf(call.Args[0]))
			}
			// P50: Moving a `[]Own` / `[]Mut` base into a different target
			// (`ys := append(xs, ...)`) consumes `xs` so `xs` and `ys` cannot
			// alias the same backing array; self-append `xs = append(xs, ...)` stays allowed.
			if !sameTargetAsBase && (baseKind == KindOwned || baseKind == KindMut) {
				b.emit(&StmtMove{Place: slicePlace, Reason: "append()", Pos: call.Args[0].Pos()})
			} else {
				b.emit(&StmtRead{Place: slicePlace, Pos: call.Args[0].Pos()})
			}
			if baseKind == KindRef || baseKind == KindMut {
				bk := BorrowShared
				if baseKind == KindMut {
					bk = BorrowMut
				}
				borrows = append(borrows, appendBorrow{local: slicePlace.Base, place: slicePlace, kind: bk, pos: call.Args[0].Pos()})
			}
		} else {
			if se, ok := unwrapParens(call.Args[0]).(*ast.SliceExpr); ok {
				if bp, ok := b.writeTargetPlaceOf(se.X); ok {
					baseSliceLocal = bp.Base
					// P50 / P131: `append(xs[:0], ...)` or `append(sh.Deref()[:0], ...)`
					// overwrites the underlying slice backing array.
					b.emit(&StmtWrite{Place: bp, Pos: call.Args[0].Pos()})
				}
			}
			b.lowerExpr(call.Args[0])
		}

		dstIsOuter := b.isOuterWriteTarget(call.Args[0])
		freshCopyableAppend := baseSliceLocal < 0 && b.isFreshSliceExpr(call.Args[0]) && b.isCopyableSliceElem(call.Args[0])
		for i := 1; i < len(call.Args); i++ {
			arg := call.Args[i]
			// P02: append(dst[:0], g) writes g into dst's backing array even
			// when the returned slice is discarded (`_ = append(...)`).
			if b.scopedParam >= 0 && !freshCopyableAppend && b.exprCarriesScopedRef(arg) {
				if dstIsOuter {
					b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
				} else if baseSliceLocal >= 0 {
					if b.scopedAliases == nil {
						b.scopedAliases = make(map[LocalID]bool)
					}
					b.scopedAliases[baseSliceLocal] = true
				}
			}
			// P41 / P35: `append([]int(nil), (*p)...)` allocates fresh storage
			// and copies scalar elements, so it does not alias/reborrow `p`.
			if freshCopyableAppend && call.Ellipsis.IsValid() && i == len(call.Args)-1 {
				if p, ok := b.placeOf(arg); ok {
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				} else {
					b.lowerExpr(arg)
				}
				continue
			}
			argKind, _, _ := b.classifyTypeForBuilder(b.info.TypeOf(arg))
			if p, ok := b.placeOf(arg); ok {
				lk := b.fn.Locals[p.Base].Kind
				if len(p.Projections) > 0 {
					lk = argKind
				}
				if lk == KindRef || lk == KindMut || argKind == KindRef || argKind == KindMut {
					bk := BorrowShared
					isMutMove := lk == KindMut || argKind == KindMut
					if isMutMove {
						bk = BorrowMut
					}
					borrows = append(borrows, appendBorrow{local: p.Base, place: p, kind: bk, move: isMutMove, pos: arg.Pos()})
					if !isMutMove {
						b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
					}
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
					borrows = append(borrows, appendBorrow{local: p.Base, place: p, kind: bk, pos: arg.Pos()})
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
			} else {
				prevEsc := b.inEscaping
				if i >= 1 && ContainsRefType(b.info.TypeOf(arg)) {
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
					if ab.move {
						if b.fn.Locals[tgt.Base].Kind == KindCopy || b.fn.Locals[tgt.Base].Kind == KindRef {
							b.upgradeLocalKind(tgt.Base, KindMut)
						}
						b.emit(&StmtReborrow{
							LoanID: -1,
							Target: tgt.Base,
							Source: ab.local,
							Kind:   ab.kind,
							Merge:  sameSlice || i > 0,
							Pos:    ab.pos,
						})
					} else {
						b.addReborrowMerge(tgt.Base, ab.local, ab.kind, ab.pos, sameSlice || i > 0)
					}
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
				if ab.move {
					b.emit(&StmtReborrow{
						LoanID: -1,
						Target: baseSliceLocal,
						Source: ab.local,
						Kind:   ab.kind,
						Merge:  true,
						Pos:    ab.pos,
					})
				} else {
					b.addReborrowMerge(baseSliceLocal, ab.local, ab.kind, ab.pos, true)
				}
			}
		}
		for _, ab := range borrows {
			if ab.move {
				b.emit(&StmtMove{Place: ab.place, Reason: "append()", Pos: ab.pos})
			}
		}
		return
	}
	if (builtinName == "delete" || builtinName == "clear" || builtinName == "copy") && len(call.Args) >= 1 {
		if builtinName == "copy" && len(call.Args) >= 2 {
			// P25: Reject copying scoped pointers/guards (e.g. `copy(dst, []*int{p})`
			// or `copy(dst, []any{g})`) into an outer slice, while allowing copies
			// of copyable scalars (`copy(out, *p)` on `[]int`).
			if b.scopedParam >= 0 && b.exprCarriesScopedRef(call.Args[1]) {
				dstElemHasRef := true
				if dstType := b.info.TypeOf(call.Args[0]); dstType != nil {
					if sl, ok := types.Unalias(dstType).Underlying().(*types.Slice); ok {
						dstElemHasRef = ContainsRefType(sl.Elem())
					}
				}
				if dstElemHasRef {
					if b.isOuterWriteTarget(call.Args[0]) {
						b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: call.Pos()})
					} else if dp, ok := b.placeOf(call.Args[0]); ok {
						if b.scopedAliases == nil {
							b.scopedAliases = make(map[LocalID]bool)
						}
						b.scopedAliases[dp.Base] = true
					}
				}
			}
			// P12: Builtin copy(dst, src) duplicates every element; reject
			// move-only owned / exclusive mutable element types (e.g. []own.Own[int]).
			if srcType := b.info.TypeOf(call.Args[1]); srcType != nil {
				if sl, ok := types.Unalias(srcType).Underlying().(*types.Slice); ok {
					elemType := sl.Elem()
					if b.treatTypeParamsOwned {
						// P103: Collect all type parameters inside wrapper elements
						// (e.g. `copy(dst, src)` on `[]Wrap[T]`).
						for _, tp := range allTypeParamsInType(elemType) {
							b.emit(&StmtGenericBoundError{
								Kind:      GenericCopyRequired,
								FuncName:  "copy",
								TypeParam: tp.Obj().Name(),
								TypeArg:   tp.Obj().Name(),
								Pos:       call.Pos(),
							})
						}
					}
					elemKind, _, _ := b.classifyTypeForBuilder(elemType)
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
			if b.isReadOnlyPlace(p) || (b.readOnlyAliases[p.Base] && p.Base != b.scopedParam) {
				b.emitReadOnlyPlaceWrite(call.Pos())
			}
			b.emit(&StmtWrite{Place: p, Pos: call.Pos()})
			// P52: `copy(dst, src)` on `[]own.Ref[T]` or `[]any` holding borrows
			// propagates `src`'s borrow origins into `dst`.
			if builtinName == "copy" && len(call.Args) >= 2 && len(p.Projections) == 0 {
				dstElemCanCarryBorrow := false
				if dstType := b.info.TypeOf(call.Args[0]); dstType != nil {
					if sl, ok := types.Unalias(dstType).Underlying().(*types.Slice); ok {
						ek, _, _ := classifyType(sl.Elem(), b.reg)
						dstElemCanCarryBorrow = ek == KindRef || ek == KindMut || isInterfaceType(sl.Elem())
					}
				}
				if dstElemCanCarryBorrow {
					if srcPlace, okS := b.placeOf(call.Args[1]); okS && (b.fn.Locals[srcPlace.Base].Kind == KindRef || b.localHoldsBorrow(srcPlace.Base)) {
						b.addReborrowMerge(p.Base, srcPlace.Base, BorrowShared, call.Pos(), true)
					}
				}
			}
		} else {
			b.lowerExpr(call.Args[0])
		}
		if len(targets) > 0 && targets[0] != nil {
			b.emit(&StmtInit{Target: *targets[0], Pos: call.Pos()})
		}
		return
	}

	if (builtinName == "len" || builtinName == "cap") && len(call.Args) == 1 {
		// P73: `len` and `cap` only inspect the slice/map/array header and never
		// move owned elements (`[]own.Own[T]`, `map[K]own.Own[V]`, `[N]own.Own[T]`).
		if p, ok := b.placeOf(call.Args[0]); ok {
			if len(p.Projections) > 0 {
				b.lowerIndexSubexprs(call.Args[0])
			}
			b.emit(&StmtRead{Place: p, Pos: call.Args[0].Pos()})
		} else {
			b.lowerExpr(call.Args[0])
		}
		if len(targets) > 0 && targets[0] != nil {
			b.emit(&StmtInit{Target: *targets[0], Pos: call.Pos()})
		}
		return
	}

	if builtinName == "new" && len(call.Args) == 1 {
		// P112: Go 1.26+ `new(expr)` accepts a value expression (not just a type)
		// and allocates a pointer initialized to its copy.
		if tv, ok := b.info.Types[call.Args[0]]; ok && !tv.IsType() {
			arg := call.Args[0]
			var tgt *Place
			if len(targets) > 0 && targets[0] != nil {
				tgt = targets[0]
			}
			if b.scopedParam >= 0 && b.exprCarriesScopedRef(arg) {
				if tgt != nil && len(tgt.Projections) == 0 && !b.capturedOuter[tgt.Base] {
					if b.scopedAliases == nil {
						b.scopedAliases = make(map[LocalID]bool)
					}
					b.scopedAliases[tgt.Base] = true
				} else if tgt == nil || b.inReturn || b.capturedOuter[tgt.Base] {
					b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: call.Pos()})
				}
			}
			if (len(b.readOnlyAliases) > 0 || len(b.readOnlyPlaces) > 0) && b.exprCarriesReadOnlyRef(arg) {
				if tgt != nil && len(tgt.Projections) == 0 {
					if b.readOnlyAliases == nil {
						b.readOnlyAliases = make(map[LocalID]bool)
					}
					b.readOnlyAliases[tgt.Base] = true
					b.fn.Locals[tgt.Base].Kind = KindRef
					b.fn.Locals[tgt.Base].IsContainer = false
				}
			}
			argType := b.info.TypeOf(arg)
			argKind, _, _ := b.classifyTypeForBuilder(argType)
			// P139: `p := new(EmbInner{A: own.New(1)})` heap-allocates an owned
			// value, so copying `p` moves ownership.
			if argKind == KindOwned && tgt != nil && len(tgt.Projections) == 0 && b.fn.Locals[tgt.Base].Kind == KindCopy {
				b.fn.Locals[tgt.Base].Kind = KindOwned
			}
			if p, ok := b.placeOf(arg); ok {
				if len(p.Projections) > 0 {
					b.lowerIndexSubexprs(arg)
				}
				effKind := b.fn.Locals[p.Base].Kind
				if len(p.Projections) > 0 {
					effKind = argKind
				}
				if effKind == KindOwned || effKind == KindMut {
					if tgt != nil && (effKind == KindMut || b.localHoldsBorrow(p.Base)) {
						b.emit(&StmtReborrow{
							LoanID: -1,
							Target: tgt.Base,
							Source: p.Base,
							Kind:   b.borrowKindOfLocal(p.Base),
							Pos:    call.Pos(),
						})
					} else if tgt != nil {
						b.emit(&StmtInit{Target: *tgt, Pos: call.Pos()})
					}
					b.emit(&StmtMove{Place: p, Reason: "new()", Pos: arg.Pos()})
					return
				}
				if effKind == KindRef || b.localHoldsBorrow(p.Base) {
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
					if tgt != nil {
						b.addReborrowMerge(tgt.Base, p.Base, b.borrowKindOfLocal(p.Base), call.Pos(), false)
					}
					return
				}
				if tgt != nil && len(p.Projections) == 0 && b.fn.Locals[p.Base].HasRef {
					b.emit(&StmtAssign{Target: *tgt, Source: p, IsMove: false, Pos: call.Pos()})
					return
				}
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				if tgt != nil {
					b.emit(&StmtInit{Target: *tgt, Pos: call.Pos()})
				}
				return
			}
			b.lowerValueArg(arg, "new()")
			if tgt != nil {
				b.emit(&StmtInit{Target: *tgt, Pos: call.Pos()})
			}
			return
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
	var uninstSig *types.Signature
	if fnObj, _ := b.calleeFunc(call.Fun); fnObj != nil {
		if orig := fnObj.Origin(); orig != nil {
			uninstSig, _ = orig.Type().(*types.Signature)
		}
	}
	userArgs := call.Args
	argParamOffset := 0
	var borrowCandidates []LocalID
	var ownerCandidates []LocalID
	var closureRetOrigins []returnedOrigin

	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
			if fnObj, ok := sel.Obj().(*types.Func); ok && fnObj.Origin() != nil {
				uninstSig, _ = fnObj.Origin().Type().(*types.Signature)
			}
			var recvPlace Place
			var hasRecv bool
			if sel.Kind() == types.MethodVal {
				// P135 / P164: Calling a user method on `m.Ptr()` (e.g. `m.Ptr().Sum()`,
				// `m.Ptr().Self()`, `m.Ptr().Leak(&saved)`): allow non-escaping scalar
				// methods even inside `return`, while rejecting methods that return a
				// reference-bearing type or take a guard-retaining argument.
				if mp, okMP := b.mutPtrCallPlace(selExpr.X); okMP {
					b.emit(&StmtWrite{Place: mp, Pos: call.Pos()})
					escapesPtr := ContainsRefType(b.info.TypeOf(call))
					if !escapesPtr {
						ptrType := b.info.TypeOf(selExpr.X)
						for _, arg := range call.Args {
							if canRetainScopedGuard(b.info.TypeOf(arg), ptrType) {
								escapesPtr = true
								break
							}
						}
					}
					if escapesPtr {
						b.emit(&StmtRawPtrEscape{Place: mp, Pos: call.Pos()})
					}
					recvPlace = mp
					hasRecv = true
				} else {
					recvPlace, hasRecv = b.resolveOrMaterializePlace(selExpr.X)
				}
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
				effRecvKind := recvKind
				if len(recvPlace.Projections) > 0 {
					effRecvKind, _, _ = b.classifyTypeForBuilder(sel.Recv())
				}
				if recvKind == KindRef || recvKind == KindMut {
					borrowCandidates = append(borrowCandidates, recvPlace.Base)
				} else if recvKind == KindShared && (b.localHoldsBorrow(recvPlace.Base) || typeContainsBorrow(sel.Recv(), b.reg)) {
					borrowCandidates = append(borrowCandidates, recvPlace.Base)
				} else if recvKind != KindShared {
					// P69: Non-borrow method receivers (e.g. `func (h *Holder) Borrow() own.Ref[int]`)
					// are return-origin candidates only when the return type is explicitly a borrow
					// (`Ref`/`Mut`/borrow-containing wrapper), not for plain Go `any`/interface returns.
					ownerCandidates = append(ownerCandidates, recvPlace.Base)
				}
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
					// P94: Value-receiver methods on owned structs (e.g. `func (b Box) Consume()`)
					// or composite Mut containers copy the struct by value into the receiver and
					// consume ownership, matching Rust `self` methods.
					isOwnedValRecv := !isInterfaceType(sel.Recv()) && (effRecvKind == KindOwned || (effRecvKind == KindMut && isContainerType(sel.Recv(), b.reg)))
					if pkgPath, typeName, _ := namedTypeInfo(sel.Recv()); (isOwnPkgPath(pkgPath) && typeName == "Own") || isOwnedValRecv {
						if b.localHoldsBorrow(recvPlace.Base) || typeContainsBorrow(sel.Recv(), b.reg) {
							tmp := b.newTemp(nil, KindRef, call.Pos())
							b.emit(&StmtReborrow{
								LoanID: -1,
								Target: tmp,
								Source: recvPlace.Base,
								Kind:   b.borrowKindOfLocal(recvPlace.Base),
								Pos:    call.Pos(),
							})
							borrowCandidates = append(borrowCandidates, tmp)
						}
						b.emit(&StmtMove{Place: recvPlace, Reason: calleeName, Pos: call.Pos()})
					} else if recvKind == KindRef && !recvLocal.IsContainer && ContainsRefType(sel.Recv()) &&
						(!isInterfaceType(sel.Recv()) || b.readOnlyAliases[recvPlace.Base] || b.isReadOnlyPlace(recvPlace)) {
						// Calling an unannotated value-receiver method on a concrete struct containing
						// slice/map/pointer fields through a read-only Ref (e.g. inside own.With), or
						// an unannotated interface method on a read-only own.With receiver (P114),
						// can mutate shared backing storage. Direct own.Ref interface receivers (P88)
						// dispatch read-only methods like own.Ref.Deref() safely.
						if b.readOnlyAliases[recvPlace.Base] && recvPlace.Base != b.scopedParam {
							b.emitReadOnlyPlaceWrite(call.Pos())
						} else {
							b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
						}
					} else {
						b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
					}
				}
			}
		} else if _, isPkg := b.info.ObjectOf(selExpr.Sel).(*types.Func); !isPkg {
			// Function value stored in a struct field, e.g., s.cb(x).
			if fp, ok := b.placeOf(call.Fun); ok {
				if ce, hasCE := b.fieldClosureEffects[fp.Key()]; hasCE {
					b.applyClosureSummary(ce, call.Pos(), false)
					closureRetOrigins = append(closureRetOrigins, ce.returnedOrigins...)
				}
				// P125: Bound method value stored in struct field (`h.fn()`).
				if mv, hasMV := b.fieldMethodVals[fp.Key()]; hasMV {
					if mv.ownType != "" {
						b.emit(&StmtRead{Place: fp, Pos: call.Fun.Pos()})
						if b.lowerOwnMethodWithRecv(call, call.Args, mv.recvPlace, mv.ownType, mv.methodName, targets) {
							return
						}
					} else if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
						b.emit(&StmtDrop{Place: mv.recvPlace, Explicit: true, Reason: mv.methodName + "()", Pos: call.Pos()})
					} else {
						b.emit(&StmtWrite{Place: mv.recvPlace, Pos: call.Pos()})
					}
				}
			}
			b.lowerExpr(call.Fun)
		}
	} else {
		// Indirect call through a local function variable, slice/map element,
		// type assertion (`a.(func())()`), immediately invoked closure, or
		// call-returned function (`makeCloser(x)()`).
		if p, ok := b.placeOf(call.Fun); ok {
			if len(p.Projections) > 0 {
				b.lowerIndexSubexprs(call.Fun)
			}
			b.emit(&StmtRead{Place: p, Pos: call.Fun.Pos()})
			if len(p.Projections) == 0 {
				// P44 / P126: Dispatch stored method expressions on `own.*` / schema methods
				// (including branch-merged slices like `if cond { fn = IntoInner } else { fn = Get }`).
				if mes, hasME := b.methodExprs[p.Base]; hasME && len(mes) > 0 && len(call.Args) >= 1 {
					recvPlace, hasRecv := b.argPlaceUnwrappingAddr(call.Args[0])
					if !hasRecv {
						recvPlace, hasRecv = b.resolveOrMaterializePlace(call.Args[0])
					}
					if hasRecv {
						if len(mes) == 1 {
							me := mes[0]
							if me.isOwn {
								if b.lowerOwnMethodWithRecv(call, call.Args[1:], recvPlace, me.typeName, me.methodName, targets) {
									return
								}
							}
							if b.isDropMethod(recvPlace.Base, me.recvType, me.sel, me.methodName) {
								b.emit(&StmtDrop{Place: recvPlace, Explicit: true, Reason: me.methodName + "()", Pos: call.Pos()})
								return
							}
						} else {
							handledAny := false
							for _, me := range mes {
								meCopy := me
								if me.isOwn && (me.methodName == "Drop" || me.methodName == "IntoInner") {
									b.emitConditionalEffect(func() {
										b.lowerOwnMethodWithRecv(call, call.Args[1:], recvPlace, meCopy.typeName, meCopy.methodName, nil)
									})
									handledAny = true
								} else if b.isDropMethod(recvPlace.Base, me.recvType, me.sel, me.methodName) {
									b.emitConditionalEffect(func() {
										b.emit(&StmtDrop{Place: recvPlace, Explicit: true, Reason: meCopy.methodName + "()", Pos: call.Pos()})
									})
									handledAny = true
								} else if me.isOwn {
									b.lowerOwnMethodWithRecv(call, call.Args[1:], recvPlace, meCopy.typeName, meCopy.methodName, targets)
									handledAny = true
								}
							}
							if handledAny {
								return
							}
						}
					}
				}
				if ce, hasCE := b.closureEffects[p.Base]; hasCE {
					b.applyClosureSummary(ce, call.Pos(), false)
					closureRetOrigins = append(closureRetOrigins, ce.returnedOrigins...)
				} else if len(b.methodVals[p.Base]) == 0 {
					// P126_b: Backward-goto fallback when `f()` is lowered before `setup: f = ...; goto run`.
					if v := b.varOfLocal(p.Base); v != nil {
						if fl, hasFL := b.preScannedClosures[v]; hasFL {
							prevClosures := len(b.closures)
							b.buildClosureFunc(fl)
							if len(b.closures) > prevClosures {
								summary := b.summarizeClosure(fl, b.closures[prevClosures])
								b.applyClosureSummary(summary, call.Pos(), false)
							}
						} else if selExpr, hasSel := b.preScannedMethodVals[v]; hasSel {
							if sel, okS := b.info.Selections[selExpr]; okS && sel.Kind() == types.MethodVal {
								if rp, okR := b.placeOf(selExpr.X); okR {
									if ownType, embFields, isOwn := resolveOwnMethodSelection(sel); isOwn {
										for _, ef := range embFields {
											rp = rp.WithField(ef)
										}
										if b.lowerOwnMethodWithRecv(call, call.Args, rp, ownType, selExpr.Sel.Name, targets) {
											return
										}
									}
								}
							}
						}
					}
				}
				if mvs, hasMV := b.methodVals[p.Base]; hasMV {
					for _, mv := range mvs {
						if mv.ownType == "Mut" {
							continue
						}
						recvKind := b.fn.Locals[mv.recvPlace.Base].Kind
						isPtrRecv := false
						if mv.sel != nil {
							if fnObj, ok := mv.sel.Obj().(*types.Func); ok {
								if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
									_, isPtrRecv = types.Unalias(msig.Recv().Type()).(*types.Pointer)
								}
							}
						}
						if isPtrRecv && recvKind != KindCopy && recvKind != KindShared && !isReadOnlyOwnMethod(mv.recvType, mv.methodName) {
							b.emit(&StmtWrite{Place: mv.recvPlace, Pos: call.Pos()})
						} else {
							b.emit(&StmtRead{Place: mv.recvPlace, Pos: call.Pos()})
						}
					}
				}
			} else {
				// P58 / P125: Indexed indirect calls (e.g. `fs[0]()`) replay aggregated
				// closure effects or bound method values stored in the slice/map.
				if ce, hasCE := b.closureEffects[p.Base]; hasCE {
					b.applyClosureSummary(ce, call.Pos(), false)
					closureRetOrigins = append(closureRetOrigins, ce.returnedOrigins...)
				}
				if mv, hasMV := b.elemMethodVals[p.Base]; hasMV {
					if mv.ownType != "" {
						if b.lowerOwnMethodWithRecv(call, call.Args, mv.recvPlace, mv.ownType, mv.methodName, targets) {
							return
						}
					} else if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
						b.emit(&StmtDrop{Place: mv.recvPlace, Explicit: true, Reason: mv.methodName + "()", Pos: call.Pos()})
					} else {
						b.emit(&StmtWrite{Place: mv.recvPlace, Pos: call.Pos()})
					}
				}
			}
		} else if ta, ok := unwrapParens(call.Fun).(*ast.TypeAssertExpr); ok {
			// P58 / P125: Type-asserted closure or method-value calls (e.g. `a.(func())()`, `a.(func(int))(99)`).
			b.lowerExpr(ta.X)
			if ap, ok := b.placeOf(ta.X); ok && len(ap.Projections) == 0 {
				if ce, hasCE := b.closureEffects[ap.Base]; hasCE {
					b.applyClosureSummary(ce, call.Pos(), false)
					closureRetOrigins = append(closureRetOrigins, ce.returnedOrigins...)
				}
				if mvs, hasMV := b.methodVals[ap.Base]; hasMV {
					for _, mv := range mvs {
						if mv.ownType != "" {
							if b.lowerOwnMethodWithRecv(call, call.Args, mv.recvPlace, mv.ownType, mv.methodName, targets) {
								return
							}
						} else if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
							b.emit(&StmtDrop{Place: mv.recvPlace, Explicit: true, Reason: mv.methodName + "()", Pos: call.Pos()})
						} else {
							b.emit(&StmtWrite{Place: mv.recvPlace, Pos: call.Pos()})
						}
					}
				}
			}
		} else if fl, ok := unwrapParens(call.Fun).(*ast.FuncLit); ok {
			prevClosures := len(b.closures)
			b.buildClosureFuncWithCallArgs(fl, call.Args)
			if len(b.closures) > prevClosures {
				summary := b.summarizeClosure(fl, b.closures[prevClosures])
				b.applyClosureSummary(summary, call.Pos(), false)
				closureRetOrigins = append(closureRetOrigins, summary.returnedOrigins...)
			}
		} else {
			// P58: Non-place indirect calls (e.g. `makeCloser(x)()`): lower the
			// callee expression so its own argument moves/borrows are checked.
			b.lowerExpr(call.Fun)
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
	var hasBoxedBorrow bool
	for i, arg := range userArgs {
		var paramType types.Type
		var uninstParamType types.Type
		sigIdx := i + argParamOffset
		if sig != nil && sig.Params().Len() > 0 {
			// P67: For variadic calls without `...` spread, unwrap the variadic
			// slice element type starting at the LAST declared parameter index
			// (`sigIdx >= sig.Params().Len()-1`), not strictly `>`.
			if sig.Variadic() && !call.Ellipsis.IsValid() && sigIdx >= sig.Params().Len()-1 {
				if sl, ok := sig.Params().At(sig.Params().Len() - 1).Type().(*types.Slice); ok {
					paramType = sl.Elem()
				}
			} else if sigIdx < sig.Params().Len() {
				paramType = sig.Params().At(sigIdx).Type()
			}
		}
		if uninstSig != nil && uninstSig.Params().Len() > 0 {
			if uninstSig.Variadic() && !call.Ellipsis.IsValid() && sigIdx >= uninstSig.Params().Len()-1 {
				if sl, ok := uninstSig.Params().At(uninstSig.Params().Len() - 1).Type().(*types.Slice); ok {
					uninstParamType = sl.Elem()
				}
			} else if sigIdx < uninstSig.Params().Len() {
				uninstParamType = uninstSig.Params().At(sigIdx).Type()
			}
		}
		if b.scopedParam >= 0 && builtinName == "" && b.exprCarriesScopedRef(arg) {
			// Passing a tracked `own.Ref[T]`/`own.Mut[T]` lock guard to a helper whose
			// parameter is also `own.Ref[T]`/`own.Mut[T]` (not a raw `*T` or `any`) is
			// safe only if no sibling parameter or mutable receiver can retain it past
			// unlock (P24 / P78: rejects `save(dst []own.Mut[int], g)`, allows `sumInto(g, []int)`).
			argType := b.info.TypeOf(arg)
			argK, _, _ := classifyType(argType, b.reg)
			paramK, _, _ := classifyType(paramType, b.reg)
			isTrackedGuardPass := (argK == KindRef || argK == KindMut) && (paramK == KindRef || paramK == KindMut)
			// P62 / P65 / P78: Passing a scoped lock guard to a local closure variable or
			// function parameter (`save(g)`), or to a generic function/method whose body
			// escapes its type parameter (`StoreGlobal(g)`), can escape past unlock.
			// Allow package-level functions and concrete methods (`svc.Reset(g)`).
			if isTrackedGuardPass {
				fnObj, _ := b.calleeFunc(call.Fun)
				if fnObj == nil {
					if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
						if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
							fnObj, _ = sel.Obj().(*types.Func)
						}
					}
				}
				if fnObj == nil {
					isTrackedGuardPass = false
				} else if reqs := b.lookupGenericReqs(fnObj); reqs != nil {
					// P151: Only reject passing a scoped guard to a generic helper if
					// THIS parameter's uninstantiated type actually references a type
					// parameter that RequiresStatic (e.g. `LogAndInc[A](tag A, g Mut[int])`
					// escapes `tag`, not `g`).
					if uninstSig != nil {
						if tps := sigAllTypeParams(uninstSig); tps != nil && tps.Len() > 0 {
							tpIdx := make(map[*types.TypeParam]int, tps.Len())
							for k := 0; k < tps.Len(); k++ {
								tpIdx[tps.At(k)] = k
							}
							for _, idx := range typeParamIndicesInType(uninstParamType, tpIdx) {
								if idx < len(reqs.RequiresStatic) && reqs.RequiresStatic[idx] {
									isTrackedGuardPass = false
									break
								}
							}
						}
					}
				}
			}
			if isTrackedGuardPass {
				for j, other := range userArgs {
					if j == i {
						continue
					}
					if canRetainScopedGuard(b.info.TypeOf(other), argType) {
						isTrackedGuardPass = false
						break
					}
				}
				if isTrackedGuardPass {
					if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
						if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
							if canRetainScopedGuard(sel.Recv(), argType) {
								isTrackedGuardPass = false
							}
						}
					}
				}
			}
			if !isTrackedGuardPass {
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
			}
		}

		// P119: If the callee is a generic function whose corresponding type
		// parameter RequiresStatic, reject passing a closure/method/local carrying a
		// non-static borrow (e.g. `fn := func() int { return r.Deref() }; StoreDirect(fn)`).
		if builtinName == "" && uninstSig != nil && uninstParamType != nil {
			if fnObj, _ := b.calleeFunc(call.Fun); fnObj != nil {
				if reqs := b.lookupGenericReqs(fnObj); reqs != nil {
					if tps := sigAllTypeParams(uninstSig); tps != nil && tps.Len() > 0 {
						tpIdx := make(map[*types.TypeParam]int, tps.Len())
						for k := 0; k < tps.Len(); k++ {
							tpIdx[tps.At(k)] = k
						}
						paramReqStatic := false
						for _, idx := range typeParamIndicesInType(uninstParamType, tpIdx) {
							if idx < len(reqs.RequiresStatic) && reqs.RequiresStatic[idx] {
								paramReqStatic = true
								break
							}
						}
						if paramReqStatic {
							if b.checkGlobalClosureOrMethodEscape(arg, arg.Pos()) {
								// StmtSpawn already emitted if closure/method captures local borrow/owned.
							} else if bp, _, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
								b.emit(&StmtSpawn{Captured: []Place{bp}, EscapeCallee: fnObj.Name(), Pos: arg.Pos()})
							}
						}
					}
				}
			}
		}

		// P26: Closure literal passed as a call argument (e.g. `call(func() { x.Set(2) })`
		// or `call(func() { x.Drop() })`): apply its write/read effects and model its
		// drop/move effects conditionally so mutations conflict with live borrows and
		// double drops trigger E002 while unverified helpers cannot discharge MustDrop.
		if fl, ok := unwrapParens(arg).(*ast.FuncLit); ok && fl.Body != nil {
			prevClosures := len(b.closures)
			b.buildClosureFunc(fl)
			if len(b.closures) > prevClosures {
				summary := b.summarizeClosure(fl, b.closures[prevClosures])
				b.applyClosureArgSummary(summary, arg.Pos())
			}
			continue
		}

		// P26: Local variable holding a closure or bound method value passed as a
		// call argument (e.g. `set := x.Set; call(set)` or `f := func() { x.Set(2) }; call(f)`).
		if ap, ok := b.placeOf(arg); ok && len(ap.Projections) == 0 {
			if ce, hasCE := b.closureEffects[ap.Base]; hasCE {
				b.emit(&StmtRead{Place: ap, Pos: arg.Pos()})
				b.applyClosureArgSummary(ce, arg.Pos())
				continue
			}
			if mvs, hasMV := b.methodVals[ap.Base]; hasMV && len(mvs) > 0 {
				b.emit(&StmtRead{Place: ap, Pos: arg.Pos()})
				for _, mv := range mvs {
					// P154: A stored `set := m.Set` on `own.Mut` already holds the
					// exclusive reborrow loan on `m` via `ap`, so passing `set` twice
					// (`callSet(set); callSet(set)`) uses `ap`'s loan without
					// self-conflicting with `m`.
					if mv.ownType == "Mut" {
						if mv.methodName == "Ptr" {
							b.emit(&StmtRawPtrEscape{Place: mv.recvPlace, Pos: arg.Pos()})
						}
						continue
					}
					if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
						mvCopy := mv
						b.emitConditionalEffect(func() {
							b.emit(&StmtDrop{Place: mvCopy.recvPlace, Explicit: true, Reason: mvCopy.methodName + "() value", Pos: arg.Pos()})
						})
					} else if mv.ownType == "Own" && mv.methodName == "IntoInner" {
						// P125: Stored `into := x.IntoInner; callInt(into)` consumes `x`.
						mvCopy := mv
						b.emitConditionalEffect(func() {
							b.emit(&StmtMove{Place: mvCopy.recvPlace, Reason: "IntoInner() value", Pos: arg.Pos()})
						})
					} else {
						recvKind := b.fn.Locals[mv.recvPlace.Base].Kind
						isPtrRecv := false
						if mv.sel != nil {
							if fnObj, ok := mv.sel.Obj().(*types.Func); ok {
								if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
									_, isPtrRecv = types.Unalias(msig.Recv().Type()).(*types.Pointer)
								}
							}
						}
						if isPtrRecv && recvKind != KindCopy && recvKind != KindShared && !isReadOnlyOwnMethod(mv.recvType, mv.methodName) {
							b.emit(&StmtWrite{Place: mv.recvPlace, Pos: arg.Pos()})
						} else {
							b.emit(&StmtRead{Place: mv.recvPlace, Pos: arg.Pos()})
						}
					}
				}
				continue
			}
		}

		// Passing a bound method value directly as an argument (e.g. `invoke(w.Drop)`
		// or `ignore(f.Close)`), OR passing a drop/move method expression directly
		// alongside its receiver (e.g. `callOnPtr((*own.Own[int]).Drop, &x)`, ev_p44):
		// model drops/moves conditionally on a synthetic CFG branch so aliasing/use-after-call
		// violations are caught without discharging MustDrop.
		if selExpr, ok := unwrapParens(arg).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodExpr {
				mName := selExpr.Sel.Name
				recvType := sel.Recv()
				for j, other := range userArgs {
					if j == i {
						continue
					}
					otherType := b.info.TypeOf(other)
					if otherType == nil || !types.AssignableTo(otherType, recvType) {
						continue
					}
					if recvPlace, hasRecv := b.argPlaceUnwrappingAddr(other); hasRecv {
						if b.isDropMethod(recvPlace.Base, recvType, sel, mName) {
							b.emitConditionalEffect(func() {
								b.emit(&StmtDrop{Place: recvPlace, Explicit: true, Reason: mName + "() method expr", Pos: arg.Pos()})
							})
						} else if pkgPath, tn, _ := namedTypeInfo(recvType); isOwnPkgPath(pkgPath) && tn == "Own" && mName == "IntoInner" {
							b.emitConditionalEffect(func() {
								b.emit(&StmtMove{Place: recvPlace, Reason: "IntoInner() method expr", Pos: arg.Pos()})
							})
						}
					}
				}
			}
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
					// P125: Passing `m.Set` or `m.Ptr` directly as a call argument
					// (`callSet(m.Set)`, `callPtr(m.Ptr)`).
					if ownType, _, isOwn := resolveOwnMethodSelection(sel); isOwn && ownType == "Mut" {
						switch mName {
						case "Set":
							b.emit(&StmtWrite{Place: recvPlace, Pos: arg.Pos()})
							continue
						case "Ptr":
							b.emit(&StmtWrite{Place: recvPlace, Pos: arg.Pos()})
							b.emit(&StmtRawPtrEscape{Place: recvPlace, Pos: arg.Pos()})
							continue
						}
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
					if isReadOnlyOwnMethod(sel.Recv(), mName) {
						b.emit(&StmtRead{Place: recvPlace, Pos: arg.Pos()})
						continue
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
					// P69 / P71: Hold a call-scoped exclusive mutable borrow for `&x`
					// so aliasing `&x, &x` in one call triggers E003 and unannotated
					// borrow-returning helpers inherit `x` as their origin.
					tmp := b.newTemp(b.info.TypeOf(arg), KindMut, arg.Pos())
					b.addBorrow(tmp, p, BorrowMut, arg.Pos())
					deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
					if len(p.Projections) == 0 {
						ownerCandidates = append(ownerCandidates, p.Base)
					} else {
						ownerCandidates = append(ownerCandidates, tmp)
					}
				} else {
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
				continue
			}
		}

		paramKind, _, _ := b.classifyTypeForBuilder(paramType)
		argType := b.info.TypeOf(arg)
		b.checkGenericInterfaceConversion(paramType, argType, arg.Pos())
		argKind, _, _ := b.classifyTypeForBuilder(argType)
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
			argHoldsBorrow := (len(argPlace.Projections) == 0 && b.localHoldsBorrow(argPlace.Base)) ||
				typeContainsBorrow(paramType, b.reg) || typeContainsBorrow(argType, b.reg)
			captureMovedBorrow := func() {
				if !argHoldsBorrow {
					return
				}
				tmp := b.newTemp(nil, KindRef, arg.Pos())
				b.emit(&StmtReborrow{
					LoanID: -1,
					Target: tmp,
					Source: argPlace.Base,
					Kind:   b.borrowKindOfLocal(argPlace.Base),
					Pos:    arg.Pos(),
				})
				borrowCandidates = append(borrowCandidates, tmp)
			}
			switch paramKind {
			case KindOwned:
				// P99: Capture borrow origins from borrow-bearing owned wrappers
				// (`Own[Ref[T]]`, `Mixed{Own, Ref}`) before moving `argPlace`.
				captureMovedBorrow()
				b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
			case KindMut:
				// P65 / P68: Composite containers holding Mut (e.g. `struct{ X Own; M Mut }`)
				// and generic parameters `func Consume[T any](v T)` instantiated with `Mut`
				// consume `argPlace` by move rather than auto-reborrowing.
				isUninstTP := false
				if uninstParamType != nil {
					_, isUninstTP = types.Unalias(uninstParamType).(*types.TypeParam)
				}
				if isContainerType(paramType, b.reg) || isUninstTP {
					captureMovedBorrow()
					b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
				} else {
					tmp := b.newTemp(paramType, KindMut, arg.Pos())
					b.addBorrow(tmp, argPlace, BorrowMut, arg.Pos())
					deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
					if !b.inDeferCall {
						deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
					}
					borrowCandidates = append(borrowCandidates, argPlace.Base)
				}
			case KindRef:
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
				borrowCandidates = append(borrowCandidates, argPlace.Base)
			default:
				if effKind == KindMut {
					if isInterfaceParam {
						// Boxing an exclusive Mut handle into `any`/interface moves it so
						// the caller cannot retain a second mutable handle, and ties any
						// returned interface value to its borrow origin.
						captureMovedBorrow()
						b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
						hasBoxedBorrow = true
					} else {
						tmp := b.newTemp(argType, KindMut, arg.Pos())
						b.addBorrow(tmp, argPlace, BorrowMut, arg.Pos())
						deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
						deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
					}
				} else if effKind == KindRef {
					// P144: Passing a read-only `//borrow:params=ref` parameter (`[]T`/`map`/`*T`)
					// to an unannotated function whose parameter is a mutable reference type
					// can mutate the read-only storage.
					if builtinName == "" && b.fn.Locals[argPlace.Base].IsParam && !b.fn.Locals[argPlace.Base].IsContainer &&
						paramType != nil && isMutableRefType(paramType) && !isSyncOrReadOnlyStdType(paramType) {
						b.emit(&StmtWrite{Place: argPlace, Pos: arg.Pos()})
					}
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
					if isInterfaceParam || argHoldsBorrow || (len(b.fn.DeclaredReturnOrigins) > 0 && ContainsRefType(argType)) {
						borrowCandidates = append(borrowCandidates, argPlace.Base)
						hasBoxedBorrow = true
					}
				} else if effKind == KindOwned && movesOwnedIntoParam(argType, paramType) {
					captureMovedBorrow()
					b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
				} else {
					if argHoldsBorrow {
						// P99: Preserve borrow origins from `own.Shared[own.Ref[T]]`
						// or other non-moved borrow-bearing wrapper arguments.
						borrowCandidates = append(borrowCandidates, argPlace.Base)
					}
					b.emit(&StmtRead{Place: argPlace, Pos: arg.Pos()})
				}
			}
		} else if paramKind == KindRef || paramKind == KindMut || argKind == KindRef || argKind == KindMut || typeContainsBorrow(paramType, b.reg) || typeContainsBorrow(argType, b.reg) || (b.inDeferCall && ContainsRefType(argType)) {
			if p, ok := b.resolveOrMaterializePlace(arg); ok {
				deferredTempReads = append(deferredTempReads, deferredArgRead{place: p, pos: arg.Pos()})
				if paramKind == KindRef || paramKind == KindMut || typeContainsBorrow(paramType, b.reg) || typeContainsBorrow(argType, b.reg) {
					borrowCandidates = append(borrowCandidates, p.Base)
				} else if isInterfaceParam {
					borrowCandidates = append(borrowCandidates, p.Base)
					hasBoxedBorrow = true
				}
			}
		} else if !b.tryLowerMutPtrEscape(arg) {
			prevEsc := b.inEscaping
			// P90: Only mark inEscaping when the argument expression itself has
			// a reference-bearing type, so scalar reads like `consumeInt(m.Ptr().A)`
			// do not trigger false E011.
			if builtinName == "" && ContainsRefType(argType) {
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
		var retIsFunc bool
		var retContainsBorrow bool
		var retIsDeclaredOriginRef bool
		if sig != nil && i < sig.Results().Len() {
			rt := sig.Results().At(i).Type()
			retKind, _, _ = classifyType(rt, b.reg)
			if !isErrorType(rt) {
				_, retIsBoxedInterface = types.Unalias(rt).Underlying().(*types.Interface)
			}
			_, retIsFunc = types.Unalias(rt).Underlying().(*types.Signature)
			retContainsBorrow = typeContainsBorrow(rt, b.reg)
			retIsDeclaredOriginRef = len(b.fn.DeclaredReturnOrigins) > 0 && ContainsRefType(rt)
		}
		// P124 / P156: Propagate outer borrow/owner origins returned by closure
		// or IIFE calls (`r2 := f()`, `r2 := func() own.Ref[int] { return r }()`).
		if len(closureRetOrigins) > 0 && (retKind == KindRef || retKind == KindMut || retContainsBorrow || retIsBoxedInterface) {
			for idx, ro := range closureRetOrigins {
				if ro.isBorrow {
					b.addBorrow(target.Base, ro.place, ro.kind, call.Pos())
				} else {
					b.addReborrowMerge(target.Base, ro.place.Base, ro.kind, call.Pos(), idx > 0)
				}
			}
			continue
		}
		_ = hasBoxedBorrow
		isExplicitBorrowRet := retKind == KindRef || retKind == KindMut || retContainsBorrow
		cands := borrowCandidates
		if isExplicitBorrowRet && len(ownerCandidates) > 0 {
			cands = append(append([]LocalID(nil), borrowCandidates...), ownerCandidates...)
		}
		if (isExplicitBorrowRet || retIsBoxedInterface || retIsFunc || retIsDeclaredOriginRef) && len(cands) > 0 {
			bkind := BorrowShared
			if retKind == KindMut {
				bkind = BorrowMut
			}
			// Without an explicit borrows_from annotation, conservatively tie
			// the returned borrow, boxed interface, or borrow-bearing wrapper
			// (P66, P69) to compatible borrow parameters. For a mutable return,
			// never emit BorrowMut from a read-only KindRef parameter (P80).
			// P134: If target.Base itself appears among the candidates (e.g.
			// `r = pickRef(r2, r)`), merge from the very first candidate so
			// `r`'s existing loan origins are not overwritten before `r` is processed.
			targetInCands := false
			for _, cand := range cands {
				if cand == target.Base {
					targetInCands = true
					break
				}
			}
			reborrowed := 0
			for _, cand := range cands {
				if retKind == KindMut && b.fn.Locals[cand].Kind == KindRef {
					continue
				}
				b.addReborrowMerge(target.Base, cand, bkind, call.Pos(), targetInCands || reborrowed > 0)
				reborrowed++
			}
			if reborrowed == 0 {
				b.emit(&StmtInit{Target: *target, Pos: call.Pos()})
			}
			continue
		}
		b.emit(&StmtInit{Target: *target, Pos: call.Pos()})
	}

	if isPanic {
		// P140: Deferred functions execute during panic unwinding before exit,
		// so deferred borrows/effects remain live up to the panic site.
		b.emitEscapedBorrowReads(call.Pos())
		b.terminate(&TermUnreachable{})
	}
}

func (b *builder) checkGenericCallInstantiation(call *ast.CallExpr) {
	if call == nil {
		return
	}
	b.checkGenericInstantiation(call.Fun, call.Pos())
}

func (b *builder) checkGenericInstantiation(expr ast.Expr, pos token.Pos) {
	if b.info == nil || expr == nil {
		return
	}
	var fnObj *types.Func
	var typeArgs *types.TypeList

	if ident := calleeInstanceIdent(expr); ident != nil {
		if inst, ok := b.info.Instances[ident]; ok && inst.TypeArgs != nil && inst.TypeArgs.Len() > 0 {
			fnObj, _ = b.calleeFunc(expr)
			typeArgs = inst.TypeArgs
		}
	}
	// P32 / P63: Also inspect methods on instantiated generic receiver types,
	// including promoted methods on embedded generic structs (e.g.
	// `type Wrapper struct{ Box[[]int] }; w.Snapshot()`).
	if typeArgs == nil {
		if selExpr, ok := unwrapParens(expr).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
				if f, ok := sel.Obj().(*types.Func); ok {
					recv := types.Unalias(sel.Recv())
					idxPath := sel.Index()
					for step := 0; step+1 < len(idxPath); step++ {
						if ptr, ok := recv.(*types.Pointer); ok {
							recv = types.Unalias(ptr.Elem())
						}
						st, ok := recv.Underlying().(*types.Struct)
						if !ok || idxPath[step] < 0 || idxPath[step] >= st.NumFields() {
							break
						}
						recv = types.Unalias(st.Field(idxPath[step]).Type())
					}
					if ptr, ok := recv.(*types.Pointer); ok {
						recv = types.Unalias(ptr.Elem())
					}
					if named, ok := recv.(*types.Named); ok && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
						fnObj = f.Origin()
						typeArgs = named.TypeArgs()
					}
				}
			}
		}
	}
	if fnObj == nil || typeArgs == nil || typeArgs.Len() == 0 {
		return
	}
	b.checkGenericFuncReqs(fnObj, typeArgs, pos)
}

// checkGenericInterfaceConversion validates generic method requirements when an
// instantiated generic concrete type is boxed into an interface (e.g.
// `var d Duper[own.Own[[]int]] = Box[own.Own[[]int]]{}`, P103).
func (b *builder) checkGenericInterfaceConversion(dstType, srcType types.Type, pos token.Pos) {
	if dstType == nil || srcType == nil {
		return
	}
	iface, ok := types.Unalias(dstType).Underlying().(*types.Interface)
	if !ok || iface.NumMethods() == 0 {
		return
	}
	recv := types.Unalias(srcType)
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = types.Unalias(ptr.Elem())
	}
	named, ok := recv.(*types.Named)
	if !ok || named.TypeArgs() == nil || named.TypeArgs().Len() == 0 {
		return
	}
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		obj, _, _ := types.LookupFieldOrMethod(srcType, true, m.Pkg(), m.Name())
		if fnObj, ok := obj.(*types.Func); ok {
			b.checkGenericFuncReqs(fnObj.Origin(), named.TypeArgs(), pos)
		}
	}
}

func exprSamePlaceAST(a, b ast.Expr) bool {
	a = unwrapParens(a)
	b = unwrapParens(b)
	switch ea := a.(type) {
	case *ast.Ident:
		eb, ok := b.(*ast.Ident)
		return ok && ea.Name == eb.Name
	case *ast.SelectorExpr:
		eb, ok := b.(*ast.SelectorExpr)
		return ok && ea.Sel.Name == eb.Sel.Name && exprSamePlaceAST(ea.X, eb.X)
	case *ast.IndexExpr:
		eb, ok := b.(*ast.IndexExpr)
		return ok && exprSamePlaceAST(ea.X, eb.X) && exprSamePlaceAST(ea.Index, eb.Index)
	case *ast.BasicLit:
		eb, ok := b.(*ast.BasicLit)
		return ok && ea.Kind == eb.Kind && ea.Value == eb.Value
	case *ast.StarExpr:
		eb, ok := b.(*ast.StarExpr)
		return ok && exprSamePlaceAST(ea.X, eb.X)
	}
	return false
}

func (b *builder) lookupGenericReqs(fnObj *types.Func) *GenericFuncReqs {
	if fnObj == nil {
		return nil
	}
	if b.genericReqs != nil {
		if reqs := b.genericReqs[fnObj]; reqs != nil {
			return reqs
		}
		if reqs := b.genericReqs[fnObj.Origin()]; reqs != nil {
			return reqs
		}
	}
	if b.genericReqsByKey != nil {
		if k := GenericFuncKey(fnObj); k != "" {
			if reqs := b.genericReqsByKey[k]; reqs != nil {
				return reqs
			}
		}
	}
	return nil
}

func (b *builder) checkGenericFuncReqs(fnObj *types.Func, typeArgs *types.TypeList, pos token.Pos) {
	if fnObj == nil || typeArgs == nil || typeArgs.Len() == 0 {
		return
	}
	if fnObj.Pkg() != nil && isOwnPkgPath(fnObj.Pkg().Path()) {
		return
	}
	reqs := b.lookupGenericReqs(fnObj)
	if reqs == nil {
		reqs = analyzeSignatureGenericReqs(fnObj)
	}
	if reqs == nil {
		return
	}
	for i := 0; i < typeArgs.Len() && i < len(reqs.RequiresCopy); i++ {
		typeArg := typeArgs.At(i)
		tpName := reqs.TypeParamNames[i]
		reqValCopy := i < len(reqs.RequiresValueCopy) && reqs.RequiresValueCopy[i]
		reqStatic := i < len(reqs.RequiresStatic) && reqs.RequiresStatic[i]
		if b.treatTypeParamsOwned {
			// P118: Propagate requirements transitively not only for bare type
			// parameters `U`, but also for composite type arguments like `Wrap[U]`.
			allTPs := allTypeParamsInType(typeArg)
			if len(allTPs) > 0 {
				ownedTPs := typeParamsOwnedByValue(typeArg)
				if reqs.RequiresCopy[i] {
					for _, tp := range ownedTPs {
						b.emit(&StmtGenericBoundError{
							Kind:      GenericCopyRequired,
							FuncName:  fnObj.Name(),
							TypeParam: tpName,
							TypeArg:   tp.Obj().Name(),
							Pos:       pos,
						})
					}
				}
				if reqValCopy {
					for _, tp := range ownedTPs {
						b.emit(&StmtGenericBoundError{
							Kind:      GenericValueCopyRequired,
							FuncName:  fnObj.Name(),
							TypeParam: tpName,
							TypeArg:   tp.Obj().Name(),
							Pos:       pos,
						})
					}
				}
				if i < len(reqs.DiscardsParam) && reqs.DiscardsParam[i] {
					for _, tp := range ownedTPs {
						b.emit(&StmtGenericBoundError{
							Kind:      GenericMustDropLeak,
							FuncName:  fnObj.Name(),
							TypeParam: tpName,
							TypeArg:   tp.Obj().Name(),
							Pos:       pos,
						})
					}
				}
				if reqStatic {
					for _, tp := range allTPs {
						b.emit(&StmtGenericBoundError{
							Kind:      GenericStaticRequired,
							FuncName:  fnObj.Name(),
							TypeParam: tpName,
							TypeArg:   tp.Obj().Name(),
							Pos:       pos,
						})
					}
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
				Pos:       pos,
			})
		} else if reqs.RequiresCopy[i] && (argKind == KindOwned || argKind == KindMut) {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericCopyRequired,
				FuncName:  fnObj.Name(),
				TypeParam: tpName,
				TypeArg:   typeArg.String(),
				Pos:       pos,
			})
		}
		if i < len(reqs.DiscardsParam) && reqs.DiscardsParam[i] && argMustDrop {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericMustDropLeak,
				FuncName:  fnObj.Name(),
				TypeParam: tpName,
				TypeArg:   typeArg.String(),
				Pos:       pos,
			})
		}
		if reqStatic && (argKind == KindRef || argKind == KindMut || typeContainsBorrow(typeArg, b.reg)) {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericStaticRequired,
				FuncName:  fnObj.Name(),
				TypeParam: tpName,
				TypeArg:   typeArg.String(),
				Pos:       pos,
			})
		}
	}
}

// typeContainsBorrow reports whether t is or recursively contains a borrow type
// (`own.Ref[T]` or `own.Mut[T]`), including inside `own.Own[own.Ref[T]]`,
// `own.Shared[own.Ref[T]]`, or mixed structs (`struct{ X Own; R Ref }`, P66).
func typeContainsBorrow(t types.Type, reg *schema.Registry) bool {
	visited := make(map[types.Type]bool)
	var walk func(cur types.Type) bool
	walk = func(cur types.Type) bool {
		if cur == nil {
			return false
		}
		cur = types.Unalias(cur)
		if visited[cur] {
			return false
		}
		visited[cur] = true
		if pkgPath, typeName, _ := namedTypeInfo(cur); isOwnPkgPath(pkgPath) && (typeName == "Ref" || typeName == "Mut") {
			return true
		}
		if named, ok := cur.(*types.Named); ok && named.TypeArgs() != nil {
			for i := 0; i < named.TypeArgs().Len(); i++ {
				if walk(named.TypeArgs().At(i)) {
					return true
				}
			}
		}
		switch u := cur.Underlying().(type) {
		case *types.Pointer:
			return walk(u.Elem())
		case *types.Slice:
			return walk(u.Elem())
		case *types.Array:
			return walk(u.Elem())
		case *types.Chan:
			return walk(u.Elem())
		case *types.Map:
			return walk(u.Key()) || walk(u.Elem())
		case *types.Struct:
			for i := 0; i < u.NumFields(); i++ {
				if walk(u.Field(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	return walk(t)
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
	if _, isIface := pt.Underlying().(*types.Interface); isIface {
		// P66: Passing an owned value into any interface (empty or non-empty)
		// moves ownership into the interface box so it cannot be duplicated or
		// type-asserted out twice.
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
