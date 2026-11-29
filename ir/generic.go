package ir

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/uhvesta/go-borrow/schema"
)

// GenericFuncReqs summarizes the ownership requirements inferred for each type
// parameter of a generic Go function by analyzing its CFG IR body.
type GenericFuncReqs struct {
	TypeParamNames    []string
	RequiresCopy      []bool // true if the body duplicates/copies values of type param i
	RequiresValueCopy []bool // true if the body shallow-copies type param i via Own.Get / Ref.Deref / Mut.Deref / Shared.Deref
	DiscardsParam     []bool // true if a direct parameter of type param i is dropped without returning/moving
}

// analyzePackageGenericReqs inspects every generic function declaration in files
// and infers per-type-parameter Copy and MustDrop requirements, including
// transitive requirements across generic-to-generic calls in the same package.
func analyzePackageGenericReqs(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry) map[*types.Func]*GenericFuncReqs {
	if info == nil {
		return nil
	}
	type genericDecl struct {
		fnObj *types.Func
		fd    *ast.FuncDecl
		sig   *types.Signature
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
			if !ok || sig.TypeParams() == nil || sig.TypeParams().Len() == 0 {
				continue
			}
			decls = append(decls, genericDecl{fnObj: fnObj, fd: fd, sig: sig})
		}
	}
	if len(decls) == 0 {
		return nil
	}

	reqsMap := make(map[*types.Func]*GenericFuncReqs, len(decls))
	for _, gd := range decls {
		n := gd.sig.TypeParams().Len()
		names := make([]string, n)
		for i := 0; i < n; i++ {
			names[i] = gd.sig.TypeParams().At(i).Obj().Name()
		}
		reqsMap[gd.fnObj] = &GenericFuncReqs{
			TypeParamNames:    names,
			RequiresCopy:      make([]bool, n),
			RequiresValueCopy: make([]bool, n),
			DiscardsParam:     make([]bool, n),
		}
	}

	// Fixed-point passes propagate transitive requirements across generic helpers
	// (e.g. `func wrap[U any](u U) (U, U) { return dup(u) }`).
	for pass := 0; pass < len(decls)+1; pass++ {
		changed := false
		for _, gd := range decls {
			tpIdx := make(map[*types.TypeParam]int, gd.sig.TypeParams().Len())
			for i := 0; i < gd.sig.TypeParams().Len(); i++ {
				tpIdx[gd.sig.TypeParams().At(i)] = i
			}
			fns := buildFuncWithClosuresOpts(fset, gd.fd, info, reg, reqsMap, true)
			if len(fns) == 0 {
				continue
			}
			gfn := fns[0]
			req := reqsMap[gd.fnObj]
			if analyzeGenericFuncIR(gfn, tpIdx, req) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	return reqsMap
}

// analyzeSignatureGenericReqs provides a conservative signature-based fallback
// for generic functions imported from other packages whose bodies are unavailable.
func analyzeSignatureGenericReqs(fnObj *types.Func) *GenericFuncReqs {
	if fnObj == nil {
		return nil
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok || sig.TypeParams() == nil || sig.TypeParams().Len() == 0 {
		return nil
	}
	n := sig.TypeParams().Len()
	req := &GenericFuncReqs{
		TypeParamNames:    make([]string, n),
		RequiresCopy:      make([]bool, n),
		RequiresValueCopy: make([]bool, n),
		DiscardsParam:     make([]bool, n),
	}
	for i := 0; i < n; i++ {
		tp := sig.TypeParams().At(i)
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

func typeParamIndexInType(t types.Type, tpIdx map[*types.TypeParam]int, visited map[types.Type]bool) int {
	if t == nil {
		return -1
	}
	t = types.Unalias(t)
	if tp, ok := t.(*types.TypeParam); ok {
		if idx, exists := tpIdx[tp]; exists {
			return idx
		}
		return -1
	}
	if visited[t] {
		return -1
	}
	visited[t] = true
	switch u := t.Underlying().(type) {
	case *types.Array:
		return typeParamIndexInType(u.Elem(), tpIdx, visited)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if idx := typeParamIndexInType(u.Field(i).Type(), tpIdx, visited); idx >= 0 {
				return idx
			}
		}
	}
	return -1
}

type genericMoveState struct {
	moved map[LocalID]bool
	live  map[LocalID]bool
}

func cloneGenericMoveState(s genericMoveState) genericMoveState {
	out := genericMoveState{
		moved: make(map[LocalID]bool, len(s.moved)),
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
		if v && !dst.moved[k] {
			dst.moved[k] = true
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

func analyzeGenericFuncIR(fn *Function, tpIdx map[*types.TypeParam]int, req *GenericFuncReqs) bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	changed := false
	localTP := make([]int, len(fn.Locals))
	directParamTP := make([]int, len(fn.Locals))
	for i, l := range fn.Locals {
		localTP[i] = typeParamIndexInType(l.Type, tpIdx, make(map[types.Type]bool))
		if l.IsParam {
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
			moved: make(map[LocalID]bool),
			live:  make(map[LocalID]bool),
		}
	}
	for _, l := range fn.Locals {
		if l.IsParam && localTP[l.ID] >= 0 {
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

	worklist := []BlockID{fn.Entry}
	for len(worklist) > 0 {
		bid := worklist[0]
		worklist = worklist[1:]
		bb := fn.Blocks[bid]
		st := cloneGenericMoveState(blockIn[bid])

		for _, stmt := range bb.Stmts {
			switch s := stmt.(type) {
			case *StmtInit:
				if len(s.Target.Projections) == 0 && int(s.Target.Base) < len(localTP) {
					delete(st.moved, s.Target.Base)
					if localTP[s.Target.Base] >= 0 {
						st.live[s.Target.Base] = true
					}
				}
			case *StmtAssign:
				if !s.InitOnly {
					if int(s.Source.Base) < len(localTP) && localTP[s.Source.Base] >= 0 {
						if st.moved[s.Source.Base] {
							markCopy(localTP[s.Source.Base])
						}
						if s.IsMove {
							st.moved[s.Source.Base] = true
							delete(st.live, s.Source.Base)
						}
					}
				}
				if len(s.Target.Projections) == 0 && int(s.Target.Base) < len(localTP) {
					delete(st.moved, s.Target.Base)
					if localTP[s.Target.Base] >= 0 {
						st.live[s.Target.Base] = true
					}
				}
			case *StmtMove:
				if int(s.Place.Base) < len(localTP) && localTP[s.Place.Base] >= 0 {
					if st.moved[s.Place.Base] {
						markCopy(localTP[s.Place.Base])
					}
					st.moved[s.Place.Base] = true
					delete(st.live, s.Place.Base)
				}
			case *StmtDrop:
				if !s.Deferred && int(s.Place.Base) < len(localTP) && localTP[s.Place.Base] >= 0 {
					if st.moved[s.Place.Base] {
						markCopy(localTP[s.Place.Base])
					}
					st.moved[s.Place.Base] = true
					delete(st.live, s.Place.Base)
				}
			case *StmtRead:
				if int(s.Place.Base) < len(localTP) && localTP[s.Place.Base] >= 0 && st.moved[s.Place.Base] {
					markCopy(localTP[s.Place.Base])
				}
			case *StmtWrite:
				if int(s.Place.Base) < len(localTP) && localTP[s.Place.Base] >= 0 && st.moved[s.Place.Base] {
					markCopy(localTP[s.Place.Base])
				}
			case *StmtBorrow:
				if int(s.Borrowed.Base) < len(localTP) && localTP[s.Borrowed.Base] >= 0 && st.moved[s.Borrowed.Base] {
					markCopy(localTP[s.Borrowed.Base])
				}
			case *StmtReturn:
				retMoved := make(map[LocalID]bool, len(st.moved))
				for k, v := range st.moved {
					retMoved[k] = v
				}
				for _, v := range s.Values {
					if int(v.Base) < len(localTP) && localTP[v.Base] >= 0 {
						if retMoved[v.Base] {
							markCopy(localTP[v.Base])
						}
						retMoved[v.Base] = true
						delete(st.live, v.Base)
					}
				}
				st.moved = retMoved
			case *StmtGenericBoundError:
				if idx, ok := tpByName[s.TypeArg]; ok {
					switch s.Kind {
					case GenericCopyRequired:
						markCopy(idx)
					case GenericValueCopyRequired:
						markValueCopy(idx)
					case GenericMustDropLeak:
						markDiscard(idx)
					}
				}
			}
		}

		if _, isRet := bb.Term.(*TermReturn); isRet {
			for id, tpI := range directParamTP {
				if tpI >= 0 && st.live[LocalID(id)] {
					markDiscard(tpI)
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
