package analyzer

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/ir"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

const ownPackagePath = "github.com/uhvesta/go-borrow/own"

// CheckPolicy enforces path-based policy restrictions (E012-E015) on pkg
// according to its resolved EffectivePolicy.
func CheckPolicy(pkg *loader.LoadedPackage, reg *schema.Registry, pol schema.EffectivePolicy) []borrowck.Diagnostic {
	if pkg == nil || pol.Mode == schema.PolicyDisabled {
		return nil
	}

	var depByPath map[string]loader.DependencyInfo
	if pol.ForbidUnannotatedImports && len(pkg.Dependencies) > 0 {
		depByPath = make(map[string]loader.DependencyInfo, len(pkg.Dependencies))
		for _, dep := range pkg.Dependencies {
			if dep.ImportPath != "" {
				depByPath[dep.ImportPath] = dep
			}
		}
	}

	var importedTypes map[string]*types.Package
	if pkg.Pkg != nil && reg != nil {
		importedTypes = make(map[string]*types.Package, len(pkg.Pkg.Imports()))
		for _, imp := range pkg.Pkg.Imports() {
			if imp != nil && imp.Path() != "" {
				importedTypes[imp.Path()] = imp
			}
		}
	}
	validatedImports := make(map[string]bool)

	var diags []borrowck.Diagnostic

	for _, file := range pkg.Files {
		if file == nil {
			continue
		}

		// E012 (forbid_unsafe / forbid_reflect), E014 (forbid_unannotated_imports),
		// and E016 (stale/unresolved schema entries on imported packages).
		for _, imp := range file.Imports {
			if imp == nil || imp.Path == nil {
				continue
			}
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}

			if pol.ForbidUnsafe && impPath == "unsafe" {
				diags = append(diags, borrowck.Diagnostic{
					Code:     borrowck.ErrForbiddenUnsafe,
					Severity: "error",
					Pos:      imp.Pos(),
					Message:  fmt.Sprintf("importing \"unsafe\" is forbidden by policy for package %q", pkg.ImportPath),
				})
				continue
			}
			if pol.ForbidReflect && impPath == "reflect" {
				diags = append(diags, borrowck.Diagnostic{
					Code:     borrowck.ErrForbiddenUnsafe,
					Severity: "error",
					Pos:      imp.Pos(),
					Message:  fmt.Sprintf("importing \"reflect\" is forbidden by policy for package %q", pkg.ImportPath),
				})
				continue
			}
			if impPkg := importedTypes[impPath]; impPkg != nil && !validatedImports[impPath] && reg != nil && reg.HasPackage(impPath) {
				validatedImports[impPath] = true
				for _, iss := range ValidatePackageSchema(impPkg, reg) {
					diags = append(diags, borrowck.Diagnostic{
						Code:     borrowck.ErrInvalidSchemaEntry,
						Severity: "error",
						Pos:      imp.Pos(),
						Message:  iss.Message,
					})
				}
			}
			if pol.ForbidUnannotatedImports {
				if !isAllowedImport(impPath, pkg, pol, depByPath, reg) {
					diags = append(diags, borrowck.Diagnostic{
						Code:     borrowck.ErrUnannotatedImport,
						Severity: "error",
						Pos:      imp.Pos(),
						Message:  fmt.Sprintf("import %q has no ownership schema; add a .borrow.toml/.borrow.yaml entry or allow_unannotated_imports exemption", impPath),
					})
				}
			}
		}

		// E013 (forbid_raw_pointers).
		if pol.ForbidRawPointers {
			diags = append(diags, checkRawPointersInFile(file, pkg, reg)...)
		}
	}

	// Also validate any schema entries registered for the target package itself (E016).
	if pkg.Pkg != nil && reg != nil && reg.HasPackage(pkg.ImportPath) {
		var pkgPos token.Pos
		if len(pkg.Files) > 0 && pkg.Files[0] != nil {
			pkgPos = pkg.Files[0].Package
		}
		for _, iss := range ValidatePackageSchema(pkg.Pkg, reg) {
			diags = append(diags, borrowck.Diagnostic{
				Code:     borrowck.ErrInvalidSchemaEntry,
				Severity: "error",
				Pos:      pkgPos,
				Message:  iss.Message,
			})
		}
	}

	// E015 (inline_directives: warn / deny / forbid + allow/expect lists).
	diags = append(diags, checkInlineDirectives(pkg, pol)...)

	return diags
}

func isAllowedImport(impPath string, pkg *loader.LoadedPackage, pol schema.EffectivePolicy, depByPath map[string]loader.DependencyInfo, reg *schema.Registry) bool {
	if impPath == "unsafe" || impPath == "reflect" || impPath == ownPackagePath {
		return true
	}
	for _, pat := range pol.AllowUnannotatedImports {
		if schema.MatchPolicyPath(pat, impPath) {
			return true
		}
	}
	if reg != nil && reg.HasPackage(impPath) {
		return true
	}
	if pkg == nil || pkg.ModulePath == "" {
		return false
	}
	// Compare Go module identities reported by `go list` for both packages.
	// This handles short module paths (e.g. "example.com/team") and separately
	// versioned nested modules (e.g. "github.com/org/repo/submod") accurately.
	if dep, ok := depByPath[impPath]; ok {
		if dep.Standard || dep.ModulePath == "" {
			return false
		}
		return dep.ModulePath == pkg.ModulePath
	}
	// Fallback when CheckPolicy is called with a synthetic LoadedPackage that
	// sets ModulePath without populating Dependencies.
	if len(depByPath) == 0 {
		return impPath == pkg.ModulePath || strings.HasPrefix(impPath, pkg.ModulePath+"/")
	}
	return false
}

func checkRawPointersInFile(file *ast.File, pkg *loader.LoadedPackage, reg *schema.Registry) []borrowck.Diagnostic {
	// Pre-collect AST nodes belonging to allowed own.* callback signatures and
	// BorrowField/BorrowFieldMut projection returns so safe scoped accessors
	// (own.With, own.WithMut, own.WithMutDo, own.BorrowField, own.BorrowFieldMut)
	// are permitted under forbid_raw_pointers without exempting arbitrary raw
	// pointers or `&local` expressions inside callback bodies.
	allowedTypeNodes := make(map[ast.Node]bool)
	allowedAddrNodes := make(map[ast.Node]bool)
	allowedPtrObjs := make(map[types.Object]bool)

	markSingleTopStar := func(expr ast.Expr) {
		if expr == nil {
			return
		}
		if star, ok := expr.(*ast.StarExpr); ok {
			allowedTypeNodes[star] = true
		}
	}

	isForbiddenRawPtrType := func(t types.Type) (*types.Pointer, bool) {
		if t == nil {
			return nil, false
		}
		ptr, ok := t.Underlying().(*types.Pointer)
		if !ok {
			return nil, false
		}
		if isSchemaOrOwnType(ptr.Elem(), reg) {
			return nil, false
		}
		return ptr, true
	}

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fnName, isOwn := resolveOwnFuncName(call.Fun, pkg.Info)
		if !isOwn {
			return true
		}
		switch fnName {
		case "With", "WithMut", "WithMutDo":
			if len(call.Args) >= 2 {
				if fl, ok := call.Args[1].(*ast.FuncLit); ok && fl.Type != nil && fl.Type.Params != nil && len(fl.Type.Params.List) >= 1 {
					markSingleTopStar(fl.Type.Params.List[0].Type)
					if len(fl.Type.Params.List[0].Names) >= 1 && pkg.Info != nil {
						if obj := pkg.Info.Defs[fl.Type.Params.List[0].Names[0]]; obj != nil {
							allowedPtrObjs[obj] = true
						}
					}
				}
			}
		case "BorrowField", "BorrowFieldMut":
			if len(call.Args) >= 2 {
				if fl, ok := call.Args[1].(*ast.FuncLit); ok && fl.Type != nil {
					var paramName string
					if fl.Type.Params != nil && len(fl.Type.Params.List) >= 1 {
						markSingleTopStar(fl.Type.Params.List[0].Type)
						if len(fl.Type.Params.List[0].Names) >= 1 {
							paramName = fl.Type.Params.List[0].Names[0].Name
							if pkg.Info != nil {
								if obj := pkg.Info.Defs[fl.Type.Params.List[0].Names[0]]; obj != nil {
									allowedPtrObjs[obj] = true
								}
							}
						}
					}
					namedResults := make(map[types.Object]bool)
					if fl.Type.Results != nil && len(fl.Type.Results.List) >= 1 {
						markSingleTopStar(fl.Type.Results.List[0].Type)
						if pkg.Info != nil {
							for _, resName := range fl.Type.Results.List[0].Names {
								if obj := pkg.Info.Defs[resName]; obj != nil {
									namedResults[obj] = true
									allowedPtrObjs[obj] = true
								}
							}
						}
					}
					// Exempt safe `&param.Field...` / `&param.Arr[i]` projections in
					// return statements or named-result assignments (without crossing
					// nested closures or intermediate raw-pointer dereferences).
					if fl.Body != nil && paramName != "" {
						ast.Inspect(fl.Body, func(bn ast.Node) bool {
							if _, isNested := bn.(*ast.FuncLit); isNested {
								return false
							}
							switch st := bn.(type) {
							case *ast.ReturnStmt:
								if len(st.Results) == 1 {
									if unary, ok := unwrapCallParens(st.Results[0]).(*ast.UnaryExpr); ok && unary.Op == token.AND {
										if isFieldChainOfIdent(unary.X, paramName, pkg.Info) {
											allowedAddrNodes[unary] = true
										}
									}
								}
							case *ast.AssignStmt:
								if len(namedResults) > 0 && len(st.Lhs) == len(st.Rhs) && pkg.Info != nil {
									for i, lhs := range st.Lhs {
										if id, ok := unwrapCallParens(lhs).(*ast.Ident); ok && namedResults[pkg.Info.ObjectOf(id)] {
											if unary, ok := unwrapCallParens(st.Rhs[i]).(*ast.UnaryExpr); ok && unary.Op == token.AND {
												if isFieldChainOfIdent(unary.X, paramName, pkg.Info) {
													allowedAddrNodes[unary] = true
												}
											}
										}
									}
								}
							}
							return true
						})
					}
				}
			}
		}
		return true
	})

	var diags []borrowck.Diagnostic
	reportedPos := make(map[token.Pos]bool)
	emit := func(pos token.Pos, msg string) {
		if pos.IsValid() && reportedPos[pos] {
			return
		}
		if pos.IsValid() {
			reportedPos[pos] = true
		}
		diags = append(diags, borrowck.Diagnostic{
			Code:     borrowck.ErrForbiddenRawPointer,
			Severity: "error",
			Pos:      pos,
			Message:  msg,
		})
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.StarExpr:
			if allowedTypeNodes[node] {
				return true
			}
			if tv, ok := pkg.Info.Types[node]; ok && tv.IsType() {
				if ptr, bad := isForbiddenRawPtrType(tv.Type); bad {
					emit(node.Pos(), fmt.Sprintf("raw pointer type %q is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", ptr.String()))
				}
				return true
			}
			// Pointer dereference `*p`: permit dereferencing scoped own.With*/BorrowField*
			// callback parameters, but reject dereferencing arbitrary raw pointers.
			if tv, ok := pkg.Info.Types[node.X]; ok && tv.Type != nil {
				if ptr, bad := isForbiddenRawPtrType(tv.Type); bad {
					if id, ok := unwrapCallParens(node.X).(*ast.Ident); ok && pkg.Info != nil && allowedPtrObjs[pkg.Info.ObjectOf(id)] {
						return true
					}
					emit(node.Pos(), fmt.Sprintf("dereferencing raw pointer %q is forbidden by strict policy; use own.With / own.WithMut instead", ptr.String()))
				}
			}
		case *ast.Ident:
			if pkg.Info == nil {
				return true
			}
			// Catch raw pointer type aliases (`type IntPtr = *int`) and defined pointer types (`type MyPtr *int`) in type positions.
			if tv, ok := pkg.Info.Types[node]; ok && tv.IsType() {
				if ptr, bad := isForbiddenRawPtrType(tv.Type); bad {
					emit(node.Pos(), fmt.Sprintf("raw pointer type %q (alias/defined as %q) is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", ptr.String(), tv.Type.String()))
				}
			}
		case *ast.SelectorExpr:
			if pkg.Info == nil {
				return true
			}
			// Flag `own.Mut.Ptr` in any form: direct call `m.Ptr()`, method value `fn := m.Ptr`,
			// or method expression `own.Mut[T].Ptr`.
			if node.Sel.Name == "Ptr" {
				if sel, ok := pkg.Info.Selections[node]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
					p, tn, _ := namedRecvInfo(sel.Recv())
					if (p == ownPackagePath || strings.HasSuffix(p, "/own")) && tn == "Mut" {
						emit(node.Pos(), "extracting raw pointer via own.Mut.Ptr is forbidden by strict policy; use own.WithMut / own.WithMutDo instead")
						return true
					}
				}
			}
			// Qualified raw pointer type alias (`pkg.IntPtr`) in type position.
			if tv, ok := pkg.Info.Types[node]; ok && tv.IsType() {
				if ptr, bad := isForbiddenRawPtrType(tv.Type); bad {
					emit(node.Pos(), fmt.Sprintf("raw pointer type %q (alias/defined as %q) is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", ptr.String(), tv.Type.String()))
				}
				return true
			}
			// Field selection or package variable yielding a forbidden raw pointer.
			if sel, ok := pkg.Info.Selections[node]; ok && sel.Kind() == types.FieldVal {
				if ptr, bad := isForbiddenRawPtrType(sel.Type()); bad {
					emit(node.Pos(), fmt.Sprintf("accessing raw pointer field %q of type %q is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", node.Sel.Name, ptr.String()))
				}
			} else if v, ok := pkg.Info.ObjectOf(node.Sel).(*types.Var); ok && !v.IsField() {
				if ptr, bad := isForbiddenRawPtrType(v.Type()); bad {
					emit(node.Pos(), fmt.Sprintf("accessing raw pointer variable %q of type %q is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", node.Sel.Name, ptr.String()))
				}
			}
		case *ast.UnaryExpr:
			if node.Op != token.AND || allowedAddrNodes[node] {
				return true
			}
			if tv, ok := pkg.Info.Types[node.X]; ok && tv.Type != nil {
				if !isSchemaOrOwnType(tv.Type, reg) {
					emit(node.Pos(), fmt.Sprintf("taking raw address of %q is forbidden by strict policy; use own.New / Borrow / BorrowMut instead", tv.Type.String()))
				}
			}
		case *ast.CallExpr:
			if pkg.Info == nil {
				return true
			}
			// Flag builtin `new(T)` allocating a forbidden raw pointer.
			if ident, ok := unwrapCallParens(node.Fun).(*ast.Ident); ok {
				if bi, ok := pkg.Info.ObjectOf(ident).(*types.Builtin); ok && bi.Name() == "new" && len(node.Args) == 1 {
					if tv, ok := pkg.Info.Types[node]; ok && tv.Type != nil {
						if ptr, bad := isForbiddenRawPtrType(tv.Type); bad {
							emit(node.Pos(), fmt.Sprintf("allocating raw pointer %q via new() is forbidden by strict policy; use own.New instead", ptr.String()))
						}
					}
					return true
				}
			}
			// Flag any function/method call returning a forbidden raw pointer (single or multi-return).
			if tv, ok := pkg.Info.Types[node]; ok && tv.Type != nil {
				if ptr, bad := isForbiddenRawPtrType(tv.Type); bad {
					emit(node.Pos(), fmt.Sprintf("call returning raw pointer %q is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", ptr.String()))
				} else if tup, ok := tv.Type.(*types.Tuple); ok {
					for i := 0; i < tup.Len(); i++ {
						if ptr, bad := isForbiddenRawPtrType(tup.At(i).Type()); bad {
							emit(node.Pos(), fmt.Sprintf("call returning raw pointer %q is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", ptr.String()))
							break
						}
					}
				}
			}
		}
		return true
	})

	return diags
}

func isFieldChainOfIdent(expr ast.Expr, rootName string, info *types.Info) bool {
	cur := unwrapCallParens(expr)
	sawStep := false
	for {
		switch e := cur.(type) {
		case *ast.SelectorExpr:
			sawStep = true
			base := unwrapCallParens(e.X)
			// Only the callback parameter itself (rootName) is allowed to be a pointer;
			// disallow dereferencing an intermediate raw pointer field (`s.RawPtr.X`).
			if id, isRoot := base.(*ast.Ident); !isRoot || id.Name != rootName {
				if info != nil {
					if bt := info.TypeOf(base); bt != nil {
						if _, isPtr := bt.Underlying().(*types.Pointer); isPtr {
							return false
						}
					}
				}
			}
			cur = base
		case *ast.IndexExpr:
			sawStep = true
			cur = unwrapCallParens(e.X)
		case *ast.Ident:
			return sawStep && e.Name == rootName
		default:
			return false
		}
	}
}

func resolveOwnFuncName(fun ast.Expr, info *types.Info) (string, bool) {
	if info == nil {
		return "", false
	}
	// Strip generic type instantiations (own.With[T, R] or own.BorrowField[T, F]).
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun = x.X
	case *ast.IndexListExpr:
		fun = x.X
	}
	var ident *ast.Ident
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		ident = f.Sel
	case *ast.Ident:
		ident = f
	}
	if ident == nil {
		return "", false
	}
	obj, ok := info.Uses[ident].(*types.Func)
	if !ok || obj.Pkg() == nil {
		return "", false
	}
	if obj.Pkg().Path() == ownPackagePath {
		return obj.Name(), true
	}
	return "", false
}

func isSchemaOrOwnType(t types.Type, reg *schema.Registry) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	pkgPath := obj.Pkg().Path()
	if pkgPath == ownPackagePath {
		return true
	}
	if reg != nil {
		if _, found := reg.LookupType(pkgPath, obj.Name()); found {
			return true
		}
	}
	return false
}

func checkInlineDirectives(pkg *loader.LoadedPackage, pol schema.EffectivePolicy) []borrowck.Diagnostic {
	if pkg == nil {
		return nil
	}
	level := pol.InlineDirectives
	if level == "" || level == schema.LintAllow {
		return nil
	}

	dirs, err := ir.ScanDirectives(pkg.ImportPath, pkg.Files)
	if err != nil {
		return nil
	}

	severity := "error"
	if level == schema.LintWarn {
		severity = "warning"
	}

	var diags []borrowck.Diagnostic
	var matchedExpect []bool
	if level != schema.LintForbid && len(pol.ExpectInlineDirectives) > 0 {
		matchedExpect = make([]bool, len(pol.ExpectInlineDirectives))
	}

	for _, dir := range dirs {
		if level == schema.LintForbid {
			diags = append(diags, borrowck.Diagnostic{
				Code:     borrowck.ErrForbiddenInlineDirective,
				Severity: "error",
				Pos:      dir.Pos,
				Message:  fmt.Sprintf("inline //borrow: directive on %s %q is forbidden by policy for package %q (inline_directives = \"forbid\" cannot be overridden)", dir.Kind, dir.Symbol, pkg.ImportPath),
			})
			continue
		}

		isLifetime := isPureLifetimeDirective(dir, pkg.Info)
		allowed := false
		for i, pat := range pol.ExpectInlineDirectives {
			if schema.MatchInlineDirectivePattern(pat, dir.Symbol, isLifetime) {
				matchedExpect[i] = true
				allowed = true
			}
		}
		for _, pat := range pol.AllowInlineDirectives {
			if schema.MatchInlineDirectivePattern(pat, dir.Symbol, isLifetime) {
				allowed = true
				break
			}
		}
		if allowed {
			continue
		}

		var msg string
		if level == schema.LintWarn {
			msg = fmt.Sprintf("inline //borrow: directive on %s %q triggers policy warning for package %q; move the contract to a workspace .borrow schema or allowlist %q in [[policies]]", dir.Kind, dir.Symbol, pkg.ImportPath, dir.Symbol)
		} else {
			msg = fmt.Sprintf("inline //borrow: directive on %s %q is denied by policy for package %q; move the contract to a workspace .borrow schema or allowlist %q in [[policies]]", dir.Kind, dir.Symbol, pkg.ImportPath, dir.Symbol)
		}
		diags = append(diags, borrowck.Diagnostic{
			Code:     borrowck.ErrForbiddenInlineDirective,
			Severity: severity,
			Pos:      dir.Pos,
			Message:  msg,
		})
	}

	if level != schema.LintForbid && len(pol.ExpectInlineDirectives) > 0 {
		pkgPos := token.NoPos
		for _, f := range pkg.Files {
			if f != nil {
				pkgPos = f.Package
				break
			}
		}
		for i, pat := range pol.ExpectInlineDirectives {
			if !matchedExpect[i] {
				diags = append(diags, borrowck.Diagnostic{
					Code:     borrowck.ErrForbiddenInlineDirective,
					Severity: "warning",
					Pos:      pkgPos,
					Message:  fmt.Sprintf("unfulfilled expect_inline_directives entry %q in package %q; remove the stale expectation or restore the //borrow: directive", pat, pkg.ImportPath),
				})
			}
		}
	}

	return diags
}

func isPureLifetimeDirective(dir ir.InlineDirective, info *types.Info) bool {
	if (dir.Kind != "func" && dir.Kind != "method") || dir.FuncSpec == nil || dir.FuncDecl == nil || info == nil {
		return false
	}
	fs := dir.FuncSpec
	hasBorrowOrigin := false
	for _, ret := range fs.Returns {
		if ret.Mode == schema.ModeRef || ret.Mode == schema.ModeMut {
			if ret.BorrowsFrom == "" {
				return false
			}
			hasBorrowOrigin = true
		} else if ret.BorrowsFrom != "" {
			return false
		}
	}
	if !hasBorrowOrigin {
		return false
	}

	fnObj, ok := info.Defs[dir.FuncDecl.Name].(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok {
		return false
	}

	// Require explicit receiver mode on methods so omitted `recv=` cannot bypass validation.
	if sig.Recv() != nil {
		if fs.Receiver == "" || !typeMatchesSafeMode(sig.Recv().Type(), fs.Receiver, safeModeRecv) {
			return false
		}
	} else if fs.Receiver != "" {
		return false
	}

	// Require explicit parameter modes matching the full signature so omitted `params=`
	// cannot silently downgrade owned/mut parameters to copy.
	params := sig.Params()
	paramCount := 0
	if params != nil {
		paramCount = params.Len()
	}
	if len(fs.Params) != paramCount {
		return false
	}
	for i, ps := range fs.Params {
		pt := params.At(i).Type()
		if ps.Variadic {
			if !sig.Variadic() || i != paramCount-1 {
				return false
			}
			if sl, ok := types.Unalias(pt).(*types.Slice); ok {
				pt = sl.Elem()
			}
		}
		if !typeMatchesSafeMode(pt, ps.Mode, safeModeParam) {
			return false
		}
	}

	results := sig.Results()
	if results == nil || len(fs.Returns) != results.Len() {
		return false
	}
	for i, rs := range fs.Returns {
		if !typeMatchesSafeMode(results.At(i).Type(), rs.Mode, safeModeReturn) {
			return false
		}
	}
	return true
}

type safeModeRole uint8

const (
	safeModeParam safeModeRole = iota
	safeModeReturn
	safeModeRecv
)

func typeMatchesSafeMode(t types.Type, mode schema.Mode, role safeModeRole) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if mode == schema.ModeCopy {
		if b, ok := t.(*types.Basic); ok {
			return b.Kind() != types.Invalid && b.Kind() != types.UnsafePointer
		}
		if errObj := types.Universe.Lookup("error"); errObj != nil && types.Identical(t, errObj.Type()) {
			return true
		}
		return false
	}

	if ptr, ok := t.(*types.Pointer); ok {
		elem := types.Unalias(ptr.Elem())
		if named, ok := elem.(*types.Named); ok {
			if obj := named.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == ownPackagePath {
				switch obj.Name() {
				case "Own":
					// A callee holding *own.Own[T] can call .Drop() / .IntoInner();
					// never allow downgrading it to ref or mut under pure-lifetime directives.
					return role == safeModeRecv && mode == schema.ModeMove
				case "Shared", "Mutex", "RWMutex":
					return mode == schema.ModeRef || mode == schema.ModeShared
				}
			}
		}
		return false
	}

	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != ownPackagePath {
		return false
	}
	switch obj.Name() {
	case "Ref":
		return mode == schema.ModeRef
	case "Mut":
		return mode == schema.ModeMut
	case "Own":
		// By-value own.Own[T] always moves ownership as a param/recv and returns owned.
		if role == safeModeReturn {
			return mode == schema.ModeOwned
		}
		return mode == schema.ModeMove
	case "Shared", "Mutex", "RWMutex":
		return mode == schema.ModeShared || mode == schema.ModeRef
	default:
		return false
	}
}
