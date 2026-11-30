package ir

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/uhvesta/go-borrow/schema"
)

// GenericFuncReqs summarizes the ownership requirements inferred for each type
// parameter of a generic Go function or method on a generic receiver type by
// analyzing its CFG IR body (and any nested closures).
type GenericFuncReqs struct {
	TypeParamNames    []string
	RequiresCopy      []bool // true if the body duplicates/copies values of type param i
	RequiresValueCopy []bool // true if the body shallow-copies type param i via Own.Get / Ref.Deref / Mut.Deref / Shared.Deref
	DiscardsParam     []bool // true if a direct parameter of type param i is dropped without returning/moving
	RequiresStatic    []bool // true if the body escapes values of type param i to a global, channel, or goroutine
}

func sigAllTypeParams(sig *types.Signature) *types.TypeParamList {
	if sig == nil {
		return nil
	}
	if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
		return sig.TypeParams()
	}
	if sig.RecvTypeParams() != nil && sig.RecvTypeParams().Len() > 0 {
		return sig.RecvTypeParams()
	}
	return nil
}

// GenericFuncKey returns a stable cross-package key for a generic function or
// method so requirements inferred from an imported package's AST can be looked
// up even when the caller references the symbol via export data (P122).
func GenericFuncKey(fnObj *types.Func) string {
	if fnObj == nil {
		return ""
	}
	if orig := fnObj.Origin(); orig != nil {
		fnObj = orig
	}
	pkgPath := ""
	if fnObj.Pkg() != nil {
		pkgPath = fnObj.Pkg().Path()
	}
	if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
		_, recvName, _ := namedTypeInfo(sig.Recv().Type())
		if recvName != "" {
			return pkgPath + "." + recvName + "." + fnObj.Name()
		}
	}
	return pkgPath + "." + fnObj.Name()
}

// AnalyzePackageGenericReqsByKey analyzes generic functions/methods in files
// and returns their inferred requirements keyed by GenericFuncKey (P122).
func AnalyzePackageGenericReqsByKey(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry, extraReqs map[string]*GenericFuncReqs) map[string]*GenericFuncReqs {
	reqsByFunc, reqsByKey := analyzePackageGenericReqsWithDeps(fset, files, info, reg, extraReqs)
	if len(reqsByKey) == 0 && len(reqsByFunc) == 0 {
		return nil
	}
	return reqsByKey
}

// analyzePackageGenericReqs inspects every generic function and generic-receiver
// method declaration in files and infers per-type-parameter Copy, ValueCopy, and
// MustDrop requirements, including transitive requirements across generic calls
// and nested closures in the same package.
func analyzePackageGenericReqs(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry) map[*types.Func]*GenericFuncReqs {
	reqsByFunc, _ := analyzePackageGenericReqsWithDeps(fset, files, info, reg, nil)
	return reqsByFunc
}

func analyzePackageGenericReqsWithDeps(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry, extraReqs map[string]*GenericFuncReqs) (map[*types.Func]*GenericFuncReqs, map[string]*GenericFuncReqs) {
	if info == nil {
		return nil, extraReqs
	}
	type genericDecl struct {
		fnObj *types.Func
		fd    *ast.FuncDecl
		tps   *types.TypeParamList
	}
	var decls []genericDecl
	for _, file := range files {
		if file == nil {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Name == nil {
				continue
			}
			fnObj, ok := info.Defs[fd.Name].(*types.Func)
			if !ok || fnObj == nil {
				continue
			}
			sig, ok := fnObj.Type().(*types.Signature)
			if !ok {
				continue
			}
			tps := sigAllTypeParams(sig)
			if tps == nil || tps.Len() == 0 {
				continue
			}
			decls = append(decls, genericDecl{fnObj: fnObj, fd: fd, tps: tps})
		}
	}
	if len(decls) == 0 {
		return nil, extraReqs
	}

	reqsMap := make(map[*types.Func]*GenericFuncReqs, len(decls))
	reqsByKey := make(map[string]*GenericFuncReqs, len(decls)+len(extraReqs))
	for k, v := range extraReqs {
		reqsByKey[k] = v
	}
	for _, gd := range decls {
		n := gd.tps.Len()
		names := make([]string, n)
		for i := 0; i < n; i++ {
			names[i] = gd.tps.At(i).Obj().Name()
		}
		req := &GenericFuncReqs{
			TypeParamNames:    names,
			RequiresCopy:      make([]bool, n),
			RequiresValueCopy: make([]bool, n),
			DiscardsParam:     make([]bool, n),
			RequiresStatic:    make([]bool, n),
		}
		reqsMap[gd.fnObj] = req
		if k := GenericFuncKey(gd.fnObj); k != "" {
			reqsByKey[k] = req
		}
	}

	// Fixed-point passes propagate transitive requirements across generic helpers
	// (e.g. `func wrap[U any](u U) (U, U) { return dup(u) }`) and nested closures
	// inside generic functions (P33).
	for pass := 0; pass < len(decls)+1; pass++ {
		changed := false
		for _, gd := range decls {
			tpIdx := make(map[*types.TypeParam]int, gd.tps.Len())
			for i := 0; i < gd.tps.Len(); i++ {
				tpIdx[gd.tps.At(i)] = i
			}
			fns := buildFuncWithClosuresOpts(fset, gd.fd, info, reg, reqsMap, reqsByKey, true)
			req := reqsMap[gd.fnObj]
			for fi, gfn := range fns {
				if analyzeGenericFuncIR(gfn, tpIdx, req, fi == 0) {
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	return reqsMap, reqsByKey
}

// analyzeSignatureGenericReqs provides a conservative signature-based fallback
// for generic functions imported from other packages whose bodies are unavailable.
func analyzeSignatureGenericReqs(fnObj *types.Func) *GenericFuncReqs {
	if fnObj == nil {
		return nil
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok {
		return nil
	}
	tps := sigAllTypeParams(sig)
	if tps == nil || tps.Len() == 0 {
		return nil
	}
	n := tps.Len()
	req := &GenericFuncReqs{
		TypeParamNames:    make([]string, n),
		RequiresCopy:      make([]bool, n),
		RequiresValueCopy: make([]bool, n),
		DiscardsParam:     make([]bool, n),
		RequiresStatic:    make([]bool, n),
	}
	for i := 0; i < n; i++ {
		tp := tps.At(i)
		req.TypeParamNames[i] = tp.Obj().Name()
		paramCount := 0
		if sig.Params() != nil {
			for j := 0; j < sig.Params().Len(); j++ {
				if types.Unalias(sig.Params().At(j).Type()) == tp {
					paramCount++
				}
			}
		}
		resultCount := 0
		if sig.Results() != nil {
			for j := 0; j < sig.Results().Len(); j++ {
				if types.Unalias(sig.Results().At(j).Type()) == tp {
					resultCount++
				}
			}
		}
		if paramCount > 0 && resultCount > paramCount {
			req.RequiresCopy[i] = true
		}
	}
	return req
}

func directTypeParamIndex(t types.Type, tpIdx map[*types.TypeParam]int) int {
	if t == nil {
		return -1
	}
	t = types.Unalias(t)
	if tp, ok := t.(*types.TypeParam); ok {
		if idx, exists := tpIdx[tp]; exists {
			return idx
		}
	}
	return -1
}

func typeParamIndicesInType(t types.Type, tpIdx map[*types.TypeParam]int) []int {
	var out []int
	seenIdx := make(map[int]bool)
	visited := make(map[types.Type]bool)
	var walk func(cur types.Type)
	walk = func(cur types.Type) {
		if cur == nil {
			return
		}
		cur = types.Unalias(cur)
		if tp, ok := cur.(*types.TypeParam); ok {
			if idx, exists := tpIdx[tp]; exists && !seenIdx[idx] {
				seenIdx[idx] = true
				out = append(out, idx)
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
		case *types.Slice:
			walk(u.Elem())
		case *types.Array:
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

// ResolvePlaceType resolves the concrete/parameterized Go type of a projected Place
// (e.g., `w.V` on `Wrap[T]` -> `T`, or `p.B` on `Pair[T, U]` -> `U`).
func ResolvePlaceType(fn *Function, p Place) types.Type {
	if int(p.Base) < 0 || int(p.Base) >= len(fn.Locals) {
		return nil
	}
	cur := fn.Locals[p.Base].Type
	for _, proj := range p.Projections {
		if cur == nil {
			return nil
		}
		cur = types.Unalias(cur)
		switch proj.Kind {
		case ProjDeref:
			if ptr, ok := cur.Underlying().(*types.Pointer); ok {
				cur = ptr.Elem()
			} else {
				return nil
			}
		case ProjIndex:
			switch u := cur.Underlying().(type) {
			case *types.Slice:
				cur = u.Elem()
			case *types.Array:
				cur = u.Elem()
			case *types.Map:
				cur = u.Elem()
			default:
				return nil
			}
		case ProjField:
			if ptr, ok := cur.Underlying().(*types.Pointer); ok {
				cur = types.Unalias(ptr.Elem())
			}
			st, ok := cur.Underlying().(*types.Struct)
			if !ok {
				return nil
			}
			var found types.Type
			for i := 0; i < st.NumFields(); i++ {
				if st.Field(i).Name() == proj.Field {
					found = st.Field(i).Type()
					break
				}
			}
			cur = found
		}
	}
	return cur
}

func placeTypeParamIndices(fn *Function, p Place, tpIdx map[*types.TypeParam]int) []int {
	t := ResolvePlaceType(fn, p)
	if t == nil {
		return nil
	}
	return typeParamIndicesInType(t, tpIdx)
}

type genericMoveState struct {
	moved map[string]Place
	live  map[LocalID]bool
}

func cloneGenericMoveState(s genericMoveState) genericMoveState {
	out := genericMoveState{
		moved: make(map[string]Place, len(s.moved)),
		live:  make(map[LocalID]bool, len(s.live)),
	}
	for k, v := range s.moved {
		out.moved[k] = v
	}
	for k, v := range s.live {
		out.live[k] = v
	}
	return out
}

func joinGenericMoveState(dst *genericMoveState, src genericMoveState) bool {
	changed := false
	for k, v := range src.moved {
		if _, ok := dst.moved[k]; !ok {
			dst.moved[k] = v
			changed = true
		}
	}
	for k, v := range src.live {
		if v && !dst.live[k] {
			dst.live[k] = true
			changed = true
		}
	}
	return changed
}

func hasGenericMovedConflict(moved map[string]Place, p Place) bool {
	for _, mp := range moved {
		if PlacesConflict(mp, p) {
			return true
		}
	}
	return false
}

// typeParamsOwnedByValue returns all type parameters stored by value inside t
// such that copying or discarding t requires those type parameters to be Copy
// (e.g. `T`, `Wrap[T]`, `[2]T`, `own.Own[T]`, `own.Mut[T]`, `[]T`? No — pointer,
// slice/map/chan headers, `own.Ref[T]`, `own.Shared[T]`, `own.Mutex[T]`, and
// `own.RWMutex[T]` are copyable handles regardless of T, P118 / P149).
func typeParamsOwnedByValue(t types.Type) []*types.TypeParam {
	var out []*types.TypeParam
	seen := make(map[*types.TypeParam]bool)
	visited := make(map[types.Type]bool)
	var walk func(cur types.Type)
	walk = func(cur types.Type) {
		if cur == nil {
			return
		}
		cur = types.Unalias(cur)
		if tp, ok := cur.(*types.TypeParam); ok {
			if !seen[tp] {
				seen[tp] = true
				out = append(out, tp)
			}
			return
		}
		if visited[cur] {
			return
		}
		visited[cur] = true
		if pkgPath, typeName, _ := namedTypeInfo(cur); isOwnPkgPath(pkgPath) {
			switch typeName {
			case "Ref", "Shared", "Mutex", "RWMutex":
				return
			case "Own", "Mut":
				if named, ok := cur.(*types.Named); ok && named.TypeArgs() != nil {
					for i := 0; i < named.TypeArgs().Len(); i++ {
						walk(named.TypeArgs().At(i))
					}
				}
				return
			}
		}
		switch u := cur.Underlying().(type) {
		case *types.Pointer, *types.Chan, *types.Signature, *types.Interface:
			return
		case *types.Slice:
			walk(u.Elem())
		case *types.Map:
			walk(u.Key())
			walk(u.Elem())
		case *types.Array:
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

func typeParamIndicesOwnedByValue(t types.Type, tpIdx map[*types.TypeParam]int) []int {
	tps := typeParamsOwnedByValue(t)
	if len(tps) == 0 {
		return nil
	}
	var out []int
	for _, tp := range tps {
		if idx, exists := tpIdx[tp]; exists {
			out = append(out, idx)
		}
	}
	return out
}

// allTypeParamsInExpr collects all *types.TypeParam referenced by any
// expression or identifier inside expr (used for RequiresStatic checks on
// globals, channels, goroutines, panic, and Mutex/RWMutex wrappers, P119).
func allTypeParamsInExpr(expr ast.Expr, info *types.Info) []*types.TypeParam {
	if expr == nil || info == nil {
		return nil
	}
	var out []*types.TypeParam
	seen := make(map[*types.TypeParam]bool)
	add := func(t types.Type) {
		for _, tp := range allTypeParamsInType(t) {
			if !seen[tp] {
				seen[tp] = true
				out = append(out, tp)
			}
		}
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok {
			add(info.TypeOf(e))
		}
		return true
	})
	return out
}

// placeIsBehindPointer reports whether reading/moving p copies a value out from
// behind a pointer indirection (e.g. `*p` on `p *T` or `b.V` on `b *Box[T]`, P120).
func placeIsBehindPointer(fn *Function, p Place) bool {
	if int(p.Base) < 0 || int(p.Base) >= len(fn.Locals) || len(p.Projections) == 0 {
		return false
	}
	cur := fn.Locals[p.Base].Type
	for _, proj := range p.Projections {
		if cur == nil {
			return false
		}
		cur = types.Unalias(cur)
		switch proj.Kind {
		case ProjDeref:
			return true
		case ProjField:
			if _, ok := cur.Underlying().(*types.Pointer); ok {
				return true
			}
			st, ok := cur.Underlying().(*types.Struct)
			if !ok {
				return false
			}
			var found types.Type
			for i := 0; i < st.NumFields(); i++ {
				if st.Field(i).Name() == proj.Field {
					found = st.Field(i).Type()
					break
				}
			}
			cur = found
		case ProjIndex:
			switch u := cur.Underlying().(type) {
			case *types.Slice:
				cur = u.Elem()
			case *types.Array:
				cur = u.Elem()
			case *types.Map:
				cur = u.Elem()
			default:
				return false
			}
		}
	}
	return false
}

func placeHasPrefix(p, prefix Place) bool {
	if p.Base != prefix.Base || len(p.Projections) < len(prefix.Projections) {
		return false
	}
	for i, pp := range prefix.Projections {
		if p.Projections[i] != pp {
			return false
		}
	}
	return true
}

func clearGenericMoved(moved map[string]Place, target Place) {
	// P150: Clearing a parent field (e.g. `o.In = fresh`) also clears any
	// moved sub-fields (`o.In.A`, `o.In.B`) under it.
	for k, mp := range moved {
		if placeHasPrefix(mp, target) {
			delete(moved, k)
		}
	}
}

func analyzeGenericFuncIR(fn *Function, tpIdx map[*types.TypeParam]int, req *GenericFuncReqs, checkParamDiscard bool) bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	changed := false
	localTPs := make([][]int, len(fn.Locals))
	directParamTP := make([]int, len(fn.Locals))
	for i, l := range fn.Locals {
		localTPs[i] = typeParamIndicesInType(l.Type, tpIdx)
		if checkParamDiscard && l.IsParam {
			directParamTP[i] = directTypeParamIndex(l.Type, tpIdx)
		} else {
			directParamTP[i] = -1
		}
	}

	tpByName := make(map[string]int, len(req.TypeParamNames))
	for i, name := range req.TypeParamNames {
		tpByName[name] = i
	}

	blockIn := make([]genericMoveState, len(fn.Blocks))
	visited := make([]bool, len(fn.Blocks))
	for i := range blockIn {
		blockIn[i] = genericMoveState{
			moved: make(map[string]Place),
			live:  make(map[LocalID]bool),
		}
	}
	for _, l := range fn.Locals {
		if l.IsParam && len(localTPs[l.ID]) > 0 {
			blockIn[fn.Entry].live[l.ID] = true
		}
	}
	visited[fn.Entry] = true

	markCopy := func(idx int) {
		if idx >= 0 && idx < len(req.RequiresCopy) && !req.RequiresCopy[idx] {
			req.RequiresCopy[idx] = true
			changed = true
		}
	}
	markValueCopy := func(idx int) {
		if idx >= 0 && idx < len(req.RequiresValueCopy) && !req.RequiresValueCopy[idx] {
			req.RequiresValueCopy[idx] = true
			changed = true
		}
	}
	markDiscard := func(idx int) {
		if idx >= 0 && idx < len(req.DiscardsParam) && !req.DiscardsParam[idx] {
			req.DiscardsParam[idx] = true
			changed = true
		}
	}
	markStatic := func(idx int) {
		if idx >= 0 && idx < len(req.RequiresStatic) && !req.RequiresStatic[idx] {
			req.RequiresStatic[idx] = true
			changed = true
		}
	}

	worklist := []BlockID{fn.Entry}
	for len(worklist) > 0 {
		bid := worklist[0]
		worklist = worklist[1:]
		bb := fn.Blocks[bid]
		st := cloneGenericMoveState(blockIn[bid])

		for _, stmt := range bb.Stmts {
			switch s := stmt.(type) {
			case *StmtInit:
				clearGenericMoved(st.moved, s.Target)
				if len(s.Target.Projections) == 0 && int(s.Target.Base) < len(localTPs) && len(localTPs[s.Target.Base]) > 0 {
					st.live[s.Target.Base] = true
				}
			case *StmtAssign:
				if !s.InitOnly {
					if int(s.Target.Base) >= 0 && int(s.Target.Base) < len(fn.Locals) && fn.Locals[s.Target.Base].IsGlobal {
						for _, tpI := range placeTypeParamIndices(fn, s.Source, tpIdx) {
							markStatic(tpI)
						}
					}
					srcTPs := placeTypeParamIndices(fn, s.Source, tpIdx)
					tgtTPs := placeTypeParamIndices(fn, s.Target, tpIdx)
					srcOwnedTPs := typeParamIndicesOwnedByValue(ResolvePlaceType(fn, s.Source), tpIdx)
					if len(srcOwnedTPs) > 0 && placeIsBehindPointer(fn, s.Source) {
						for _, tpI := range srcOwnedTPs {
							markCopy(tpI)
						}
					}
					if s.IsMove && !checkParamDiscard && !fn.IsSingleCallClosure &&
						int(s.Source.Base) >= 0 && int(s.Source.Base) < len(fn.Locals) && fn.Locals[s.Source.Base].IsCapturedOuter {
						for _, tpI := range srcOwnedTPs {
							markCopy(tpI)
						}
					}
					if hasGenericMovedConflict(st.moved, s.Source) {
						for _, tpI := range srcTPs {
							markCopy(tpI)
						}
						if len(srcTPs) == 0 {
							for _, tpI := range tgtTPs {
								markCopy(tpI)
							}
						}
					}
					if s.IsMove {
						st.moved[s.Source.Key()] = s.Source
						if len(s.Source.Projections) == 0 {
							delete(st.live, s.Source.Base)
						}
					}
				}
				clearGenericMoved(st.moved, s.Target)
				if len(s.Target.Projections) == 0 && int(s.Target.Base) < len(localTPs) && len(localTPs[s.Target.Base]) > 0 {
					st.live[s.Target.Base] = true
				}
			case *StmtMove:
				ownedTPs := typeParamIndicesOwnedByValue(ResolvePlaceType(fn, s.Place), tpIdx)
				if len(ownedTPs) > 0 && placeIsBehindPointer(fn, s.Place) {
					for _, tpI := range ownedTPs {
						markCopy(tpI)
					}
				}
				if !checkParamDiscard && !fn.IsSingleCallClosure &&
					int(s.Place.Base) >= 0 && int(s.Place.Base) < len(fn.Locals) && fn.Locals[s.Place.Base].IsCapturedOuter {
					for _, tpI := range ownedTPs {
						markCopy(tpI)
					}
				}
				if tpIs := placeTypeParamIndices(fn, s.Place, tpIdx); len(tpIs) > 0 {
					if hasGenericMovedConflict(st.moved, s.Place) {
						for _, tpI := range tpIs {
							markCopy(tpI)
						}
					}
				}
				st.moved[s.Place.Key()] = s.Place
				if len(s.Place.Projections) == 0 {
					delete(st.live, s.Place.Base)
				}
			case *StmtDrop:
				if !s.Deferred {
					if tpIs := placeTypeParamIndices(fn, s.Place, tpIdx); len(tpIs) > 0 {
						if hasGenericMovedConflict(st.moved, s.Place) {
							for _, tpI := range tpIs {
								markCopy(tpI)
							}
						}
						st.moved[s.Place.Key()] = s.Place
						if len(s.Place.Projections) == 0 {
							delete(st.live, s.Place.Base)
						}
					}
				}
			case *StmtRead:
				if tpIs := placeTypeParamIndices(fn, s.Place, tpIdx); len(tpIs) > 0 && hasGenericMovedConflict(st.moved, s.Place) {
					for _, tpI := range tpIs {
						markCopy(tpI)
					}
				}
			case *StmtWrite:
				if tpIs := placeTypeParamIndices(fn, s.Place, tpIdx); len(tpIs) > 0 && hasGenericMovedConflict(st.moved, s.Place) {
					for _, tpI := range tpIs {
						markCopy(tpI)
					}
				}
			case *StmtBorrow:
				if int(s.Target) >= 0 && int(s.Target) < len(fn.Locals) && fn.Locals[s.Target].IsGlobal {
					for _, tpI := range placeTypeParamIndices(fn, s.Borrowed, tpIdx) {
						markStatic(tpI)
					}
				}
				if tpIs := placeTypeParamIndices(fn, s.Borrowed, tpIdx); len(tpIs) > 0 && hasGenericMovedConflict(st.moved, s.Borrowed) {
					for _, tpI := range tpIs {
						markCopy(tpI)
					}
				}
			case *StmtReborrow:
				if int(s.Target) >= 0 && int(s.Target) < len(fn.Locals) && fn.Locals[s.Target].IsGlobal {
					if int(s.Source) >= 0 && int(s.Source) < len(localTPs) {
						for _, tpI := range localTPs[s.Source] {
							markStatic(tpI)
						}
					}
				}
			case *StmtReturn:
				retMoved := make(map[string]Place, len(st.moved))
				for k, v := range st.moved {
					retMoved[k] = v
				}
				for _, v := range s.Values {
					// P149: Copyable generic wrappers (`own.Ref[T]`, `own.Shared[T]`,
					// `own.Mutex[T]`, `*T`) do not move or require `T: Copy` when returned twice.
					ownedTPs := typeParamIndicesOwnedByValue(ResolvePlaceType(fn, v), tpIdx)
					if len(ownedTPs) > 0 {
						if placeIsBehindPointer(fn, v) {
							for _, tpI := range ownedTPs {
								markCopy(tpI)
							}
						}
						if !checkParamDiscard && !fn.IsSingleCallClosure &&
							int(v.Base) >= 0 && int(v.Base) < len(fn.Locals) && fn.Locals[v.Base].IsCapturedOuter {
							for _, tpI := range ownedTPs {
								markCopy(tpI)
							}
						}
						if hasGenericMovedConflict(retMoved, v) {
							for _, tpI := range ownedTPs {
								markCopy(tpI)
							}
						}
						retMoved[v.Key()] = v
						if len(v.Projections) == 0 {
							delete(st.live, v.Base)
						}
					} else if tpIs := placeTypeParamIndices(fn, v, tpIdx); len(tpIs) > 0 && hasGenericMovedConflict(retMoved, v) {
						for _, tpI := range tpIs {
							markCopy(tpI)
						}
					}
				}
				st.moved = retMoved
			case *StmtSpawn:
				for _, capPlace := range s.Captured {
					for _, tpI := range placeTypeParamIndices(fn, capPlace, tpIdx) {
						markStatic(tpI)
					}
				}
			case *StmtGenericBoundError:
				if idx, ok := tpByName[s.TypeArg]; ok {
					switch s.Kind {
					case GenericCopyRequired:
						markCopy(idx)
					case GenericValueCopyRequired:
						markValueCopy(idx)
					case GenericMustDropLeak:
						markDiscard(idx)
					case GenericStaticRequired:
						markStatic(idx)
					}
				}
			}
		}

		if checkParamDiscard {
			if _, isRet := bb.Term.(*TermReturn); isRet {
				for id, tpI := range directParamTP {
					if tpI >= 0 && st.live[LocalID(id)] {
						markDiscard(tpI)
					}
				}
			}
		}

		if bb.Term == nil {
			continue
		}
		for _, succ := range bb.Term.Successors() {
			if !visited[succ] {
				visited[succ] = true
				blockIn[succ] = cloneGenericMoveState(st)
				worklist = append(worklist, succ)
			} else if joinGenericMoveState(&blockIn[succ], st) {
				worklist = append(worklist, succ)
			}
		}
	}

	return changed
}

func calleeInstanceIdent(fun ast.Expr) *ast.Ident {
	fun = unwrapParens(fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = unwrapParens(f.X)
	case *ast.IndexListExpr:
		fun = unwrapParens(f.X)
	}
	switch f := fun.(type) {
	case *ast.Ident:
		return f
	case *ast.SelectorExpr:
		return f.Sel
	}
	return nil
}
