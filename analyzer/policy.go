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
	// BorrowField/BorrowFieldMut projection closures so safe scoped accessors
	// (own.With, own.WithMut, own.WithMutDo, own.BorrowField, own.BorrowFieldMut)
	// are permitted under forbid_raw_pointers.
	allowedTypeNodes := make(map[ast.Node]bool)
	allowedAddrNodes := make(map[ast.Node]bool)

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
				if fl, ok := call.Args[1].(*ast.FuncLit); ok && fl.Type != nil {
					markNodes(fl.Type.Params, allowedTypeNodes)
				}
			}
		case "BorrowField", "BorrowFieldMut":
			if len(call.Args) >= 2 {
				if fl, ok := call.Args[1].(*ast.FuncLit); ok {
					if fl.Type != nil {
						markNodes(fl.Type, allowedTypeNodes)
					}
					if fl.Body != nil {
						markNodes(fl.Body, allowedAddrNodes)
					}
				}
			}
		}
		return true
	})

	var diags []borrowck.Diagnostic
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.StarExpr:
			if allowedTypeNodes[node] {
				return true
			}
			// Only flag *T in type positions (not pointer dereference expressions *p).
			if tv, ok := pkg.Info.Types[node]; ok && tv.IsType() {
				if ptr, ok := tv.Type.(*types.Pointer); ok && !isSchemaOrOwnType(ptr.Elem(), reg) {
					diags = append(diags, borrowck.Diagnostic{
						Code:     borrowck.ErrForbiddenRawPointer,
						Severity: "error",
						Pos:      node.Pos(),
						Message:  fmt.Sprintf("raw pointer type %q is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type", ptr.String()),
					})
				}
			}
		case *ast.UnaryExpr:
			if node.Op != token.AND || allowedAddrNodes[node] {
				return true
			}
			if tv, ok := pkg.Info.Types[node.X]; ok && tv.Type != nil {
				if !isSchemaOrOwnType(tv.Type, reg) {
					diags = append(diags, borrowck.Diagnostic{
						Code:     borrowck.ErrForbiddenRawPointer,
						Severity: "error",
						Pos:      node.Pos(),
						Message:  fmt.Sprintf("taking raw address of %q is forbidden by strict policy; use own.New / Borrow / BorrowMut instead", tv.Type.String()),
					})
				}
			}
		}
		return true
	})

	return diags
}

func markNodes(root ast.Node, set map[ast.Node]bool) {
	if root == nil {
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		if n != nil {
			set[n] = true
		}
		return true
	})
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
		if ret.BorrowsFrom != "" {
			hasBorrowOrigin = true
			break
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

	if fs.Receiver != "" {
		if sig.Recv() == nil || !typeMatchesSafeMode(sig.Recv().Type(), fs.Receiver, true) {
			return false
		}
	}
	if len(fs.Params) > 0 {
		params := sig.Params()
		if params == nil || len(fs.Params) != params.Len() {
			return false
		}
		for i, ps := range fs.Params {
			pt := params.At(i).Type()
			if ps.Variadic {
				if !sig.Variadic() || i != params.Len()-1 {
					return false
				}
				if sl, ok := types.Unalias(pt).(*types.Slice); ok {
					pt = sl.Elem()
				}
			}
			if !typeMatchesSafeMode(pt, ps.Mode, false) {
				return false
			}
		}
	}
	results := sig.Results()
	if results == nil || len(fs.Returns) != results.Len() {
		return false
	}
	for i, rs := range fs.Returns {
		if !typeMatchesSafeMode(results.At(i).Type(), rs.Mode, false) {
			return false
		}
	}
	return true
}

func typeMatchesSafeMode(t types.Type, mode schema.Mode, isRecv bool) bool {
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
					return mode == schema.ModeRef || mode == schema.ModeMut || (isRecv && mode == schema.ModeMove)
				case "Shared":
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
		return mode == schema.ModeOwned || mode == schema.ModeMove || mode == schema.ModeRef || mode == schema.ModeMut
	case "Shared":
		return mode == schema.ModeShared || mode == schema.ModeRef
	default:
		return false
	}
}
