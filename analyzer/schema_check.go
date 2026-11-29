package analyzer

import (
	"fmt"
	"go/token"
	"go/types"
	"sort"
	"strings"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

// SchemaIssue describes a single unresolved symbol or incompatible signature
// found when validating a registered schema against a compiled Go package.
type SchemaIssue struct {
	Package string
	Symbol  string
	Message string
}

// ValidatePackageSchema validates all schema entries registered for tpkg.Path()
// in reg against the actual exported and package-scope declarations in tpkg.
func ValidatePackageSchema(tpkg *types.Package, reg *schema.Registry) []SchemaIssue {
	if tpkg == nil || reg == nil {
		return nil
	}
	pkgPath := tpkg.Path()
	spec, ok := reg.PackageSpec(pkgPath)
	if !ok {
		return nil
	}
	scope := tpkg.Scope()
	if scope == nil {
		return nil
	}

	var issues []SchemaIssue

	// 1. Validate types and their drop_methods.
	typeNames := make([]string, 0, len(spec.Types))
	for name := range spec.Types {
		typeNames = append(typeNames, name)
	}
	sort.Strings(typeNames)
	for _, typeName := range typeNames {
		ts := spec.Types[typeName]
		obj := scope.Lookup(typeName)
		tn, ok := obj.(*types.TypeName)
		if !ok {
			issues = append(issues, SchemaIssue{
				Package: pkgPath,
				Symbol:  "type " + typeName,
				Message: fmt.Sprintf("schema for %q references unresolved type %q", pkgPath, typeName),
			})
			continue
		}
		if tn.IsAlias() {
			issues = append(issues, SchemaIssue{
				Package: pkgPath,
				Symbol:  "type " + typeName,
				Message: fmt.Sprintf("schema for %q type %q targets a Go type alias (underlying %q); annotate the concrete target type instead", pkgPath, typeName, types.Unalias(tn.Type()).String()),
			})
			continue
		}
		for _, dm := range ts.DropMethods {
			if !hasMethodOnType(tn.Type(), tpkg, dm) {
				issues = append(issues, SchemaIssue{
					Package: pkgPath,
					Symbol:  fmt.Sprintf("type %s drop_method %s", typeName, dm),
					Message: fmt.Sprintf("schema for %q type %q references unresolved drop_method %q", pkgPath, typeName, dm),
				})
			}
		}
	}

	// 2. Validate package-level functions and their signatures.
	funcNames := make([]string, 0, len(spec.Functions))
	for name := range spec.Functions {
		funcNames = append(funcNames, name)
	}
	sort.Strings(funcNames)
	for _, funcName := range funcNames {
		fs := spec.Functions[funcName]
		obj := scope.Lookup(funcName)
		fn, ok := obj.(*types.Func)
		if !ok {
			issues = append(issues, SchemaIssue{
				Package: pkgPath,
				Symbol:  "func " + funcName,
				Message: fmt.Sprintf("schema for %q references unresolved function %q", pkgPath, funcName),
			})
			continue
		}
		if sig, ok := fn.Type().(*types.Signature); ok {
			if msg := checkSignatureCompat(pkgPath, "function "+funcName, fs, sig); msg != "" {
				issues = append(issues, SchemaIssue{
					Package: pkgPath,
					Symbol:  "func " + funcName,
					Message: msg,
				})
			}
		}
	}

	// 3. Validate methods and their signatures.
	methodKeys := make([]string, 0, len(spec.Methods))
	for key := range spec.Methods {
		methodKeys = append(methodKeys, key)
	}
	sort.Strings(methodKeys)
	for _, methodKey := range methodKeys {
		ms := spec.Methods[methodKey]
		typeName, methodName, isPtr, ok := parseMethodKey(methodKey)
		if !ok {
			issues = append(issues, SchemaIssue{
				Package: pkgPath,
				Symbol:  "method " + methodKey,
				Message: fmt.Sprintf("schema for %q has malformed method key %q (expected \"(*T).M\" or \"(T).M\")", pkgPath, methodKey),
			})
			continue
		}
		obj := scope.Lookup(typeName)
		tn, ok := obj.(*types.TypeName)
		if !ok {
			issues = append(issues, SchemaIssue{
				Package: pkgPath,
				Symbol:  "method " + methodKey,
				Message: fmt.Sprintf("schema for %q method %q references unresolved receiver type %q", pkgPath, methodKey, typeName),
			})
			continue
		}
		recvType := tn.Type()
		if isPtr {
			recvType = types.NewPointer(recvType)
		}
		mObj, _, _ := types.LookupFieldOrMethod(recvType, true, tpkg, methodName)
		mFn, ok := mObj.(*types.Func)
		if !ok {
			// Also check pointer receiver fallback when written as (T).M on a concrete type.
			if !isPtr {
				mObj, _, _ = types.LookupFieldOrMethod(types.NewPointer(tn.Type()), true, tpkg, methodName)
				mFn, ok = mObj.(*types.Func)
			}
		}
		if !ok {
			issues = append(issues, SchemaIssue{
				Package: pkgPath,
				Symbol:  "method " + methodKey,
				Message: fmt.Sprintf("schema for %q references unresolved method %q", pkgPath, methodKey),
			})
			continue
		}
		if sig, ok := mFn.Type().(*types.Signature); ok {
			// Reject consumer schemas overriding a promoted producer-locked method
			// (e.g. overriding (*MyFile).Close when Close is promoted from *os.File).
			if sig.Recv() != nil {
				declPkg, declType, declPtr := namedRecvInfo(sig.Recv().Type())
				if declPkg != "" && (declPkg != pkgPath || declType != typeName) {
					if prodLoc, locked := reg.IsMethodLocked(declPkg, declType, declPtr, methodName); locked {
						if _, outerLocked := reg.IsMethodLocked(pkgPath, typeName, isPtr, methodName); !outerLocked {
							issues = append(issues, SchemaIssue{
								Package: pkgPath,
								Symbol:  "method " + methodKey,
								Message: fmt.Sprintf("consumer schema for %q method %q cannot override promoted producer-locked method %s.(%s).%s (declared in %s)", pkgPath, methodKey, declPkg, declType, methodName, prodLoc),
							})
							continue
						}
					}
				}
			}
			if msg := checkSignatureCompat(pkgPath, "method "+methodKey, ms, sig); msg != "" {
				issues = append(issues, SchemaIssue{
					Package: pkgPath,
					Symbol:  "method " + methodKey,
					Message: msg,
				})
			}
		}
	}

	return issues
}

func hasMethodOnType(t types.Type, pkg *types.Package, methodName string) bool {
	if obj, _, _ := types.LookupFieldOrMethod(t, true, pkg, methodName); obj != nil {
		if _, ok := obj.(*types.Func); ok {
			return true
		}
	}
	if obj, _, _ := types.LookupFieldOrMethod(types.NewPointer(t), true, pkg, methodName); obj != nil {
		if _, ok := obj.(*types.Func); ok {
			return true
		}
	}
	return false
}

func parseMethodKey(key string) (typeName, methodName string, isPtr bool, ok bool) {
	if !strings.HasPrefix(key, "(") {
		return "", "", false, false
	}
	closeIdx := strings.Index(key, ").")
	if closeIdx <= 1 || closeIdx+2 >= len(key) {
		return "", "", false, false
	}
	recv := key[1:closeIdx]
	methodName = key[closeIdx+2:]
	if strings.HasPrefix(recv, "*") {
		isPtr = true
		recv = strings.TrimPrefix(recv, "*")
	}
	if recv == "" || methodName == "" {
		return "", "", false, false
	}
	return recv, methodName, isPtr, true
}

func checkSignatureCompat(pkgPath, label string, fs schema.FuncSpec, sig *types.Signature) string {
	if fs.Params != nil {
		gotParams := sig.Params().Len()
		if len(fs.Params) != gotParams {
			return fmt.Sprintf("schema for %q %s declares %d param(s), but installed signature has %d", pkgPath, label, len(fs.Params), gotParams)
		}
		if len(fs.Params) > 0 {
			lastVariadic := fs.Params[len(fs.Params)-1].Variadic
			if lastVariadic && !sig.Variadic() {
				return fmt.Sprintf("schema for %q %s marks last param as variadic, but installed signature is not variadic", pkgPath, label)
			}
			if !lastVariadic && sig.Variadic() {
				return fmt.Sprintf("schema for %q %s omits variadic on last param, but installed signature is variadic", pkgPath, label)
			}
		}
	}
	if fs.Returns != nil {
		gotResults := sig.Results().Len()
		if len(fs.Returns) != gotResults {
			return fmt.Sprintf("schema for %q %s declares %d return(s), but installed signature has %d", pkgPath, label, len(fs.Returns), gotResults)
		}
	}
	return ""
}

// CheckSchemas loads target packages and validates every registered schema
// entry matching a loaded target package or any of its imported packages
// against the installed Go type information.
func CheckSchemas(workDir string, patterns []string, cfg Config) ([]PackageResult, error) {
	if workDir == "" {
		workDir = "."
	}
	absWorkDir, err := canonicalPath(workDir)
	if err != nil {
		return nil, fmt.Errorf("analyzer: resolve dir %q: %w", workDir, err)
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	pkgs, err := loader.LoadPackages(absWorkDir, patterns)
	if err != nil {
		return nil, fmt.Errorf("analyzer: load packages: %w", err)
	}

	pkgRegs, defaultReg, err := buildPackageRegistries(absWorkDir, pkgs, cfg)
	if err != nil {
		return nil, err
	}

	// Collect all unique registries (root + any nested .borrow/ registries) and
	// all reachable package paths (targets + transitive imports + user-declared schema packages).
	seenRegs := map[*schema.Registry]bool{defaultReg: true}
	allRegs := []*schema.Registry{defaultReg}
	for _, pkg := range pkgs {
		if r := pkgRegs[pkg]; r != nil && !seenRegs[r] {
			seenRegs[r] = true
			allRegs = append(allRegs, r)
		}
	}

	targetTypes := make(map[string]*types.Package, len(pkgs))
	byPath := make(map[string]*types.Package)
	var visit func(tp *types.Package)
	visit = func(tp *types.Package) {
		if tp == nil || tp.Path() == "" {
			return
		}
		if _, seen := byPath[tp.Path()]; seen {
			return
		}
		byPath[tp.Path()] = tp
		for _, imp := range tp.Imports() {
			visit(imp)
		}
	}
	for _, lp := range pkgs {
		if lp != nil && lp.Pkg != nil {
			targetTypes[lp.Pkg.Path()] = lp.Pkg
			visit(lp.Pkg)
		}
	}

	pathSet := make(map[string]bool)
	userDeclared := make(map[string]bool)
	for _, r := range allRegs {
		for p := range byPath {
			if r.HasPackage(p) {
				pathSet[p] = true
			}
		}
		for _, up := range r.UserPackages() {
			if r.HasPackage(up) {
				pathSet[up] = true
				userDeclared[up] = true
			}
		}
	}

	paths := make([]string, 0, len(pathSet))
	var needDirect []string
	for p := range pathSet {
		paths = append(paths, p)
		if _, isTarget := targetTypes[p]; !isTarget {
			needDirect = append(needDirect, p)
		}
	}
	sort.Strings(paths)

	// Load each non-target package directly so validation inspects the package's
	// complete declaration scope instead of partial transitive gc export stubs.
	var directTypes map[string]*types.Package
	if len(needDirect) > 0 {
		directTypes, err = loader.LoadPackageTypes(absWorkDir, needDirect)
		if err != nil {
			return nil, fmt.Errorf("analyzer: load packages for schema check: %w", err)
		}
	}

	var results []PackageResult
	for _, p := range paths {
		tp := targetTypes[p]
		if tp == nil {
			tp = directTypes[p]
		}
		if tp == nil {
			tp = byPath[p]
		}
		if tp == nil {
			if userDeclared[p] {
				results = append(results, PackageResult{
					ImportPath: p,
					Diagnostics: []borrowck.Diagnostic{{
						Code:     borrowck.ErrInvalidSchemaEntry,
						Severity: "error",
						Pos:      token.NoPos,
						Message:  fmt.Sprintf("schema references unresolved package %q", p),
					}},
				})
			}
			continue
		}
		seenMsg := make(map[string]bool)
		var diags []borrowck.Diagnostic
		for _, r := range allRegs {
			for _, iss := range ValidatePackageSchema(tp, r) {
				if seenMsg[iss.Message] {
					continue
				}
				seenMsg[iss.Message] = true
				diags = append(diags, borrowck.Diagnostic{
					Code:     borrowck.ErrInvalidSchemaEntry,
					Severity: "error",
					Pos:      token.NoPos,
					Message:  iss.Message,
				})
			}
		}
		if len(diags) == 0 {
			continue
		}
		results = append(results, PackageResult{
			ImportPath:  p,
			Diagnostics: diags,
		})
	}
	return results, nil
}
