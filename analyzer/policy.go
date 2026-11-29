package analyzer

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

const ownPackagePath = "github.com/uhvesta/go-borrow/own"

// CheckPolicy enforces path-based policy restrictions (E012-E014) on pkg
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

	var diags []borrowck.Diagnostic

	for _, file := range pkg.Files {
		if file == nil {
			continue
		}

		// E012 (forbid_unsafe / forbid_reflect) and E014 (forbid_unannotated_imports).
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
			if pol.ForbidUnannotatedImports {
				if !isAllowedImport(impPath, pkg, depByPath, reg) {
					diags = append(diags, borrowck.Diagnostic{
						Code:     borrowck.ErrUnannotatedImport,
						Severity: "error",
						Pos:      imp.Pos(),
						Message:  fmt.Sprintf("import %q has no ownership schema; add a .borrow.toml/.borrow.yaml entry or exempt this package", impPath),
					})
				}
			}
		}

		// E013 (forbid_raw_pointers).
		if pol.ForbidRawPointers {
			diags = append(diags, checkRawPointersInFile(file, pkg, reg)...)
		}
	}

	return diags
}

func isAllowedImport(impPath string, pkg *loader.LoadedPackage, depByPath map[string]loader.DependencyInfo, reg *schema.Registry) bool {
	if impPath == "unsafe" || impPath == "reflect" || impPath == ownPackagePath {
		return true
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
