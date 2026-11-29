package analyzer

import (
	"fmt"
	"go/ast"
	"go/types"
	"sort"
	"strings"

	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

// SymbolCoverageEntry reports whether calls to a single external function or
// method resolved to an explicit ownership contract in the schema registry or
// fell back to default type/signature inference.
type SymbolCoverageEntry struct {
	Package    string   `json:"package"`
	Symbol     string   `json:"symbol"`
	Kind       string   `json:"kind"` // "func" or "method"
	Contracted bool     `json:"contracted"`
	CallCount  int      `json:"call_count"`
	Callers    []string `json:"callers,omitempty"`
}

// CoverageReport summarizes per-symbol external contract coverage across a set
// of analyzed packages, aiding gradual strict-mode rollout.
type CoverageReport struct {
	Entries           []SymbolCoverageEntry `json:"entries"`
	TotalSymbols      int                   `json:"total_symbols"`
	ContractedSymbols int                   `json:"contracted_symbols"`
	InferredSymbols   int                   `json:"inferred_symbols"`
	TotalCalls        int                   `json:"total_calls"`
	ContractedCalls   int                   `json:"contracted_calls"`
	InferredCalls     int                   `json:"inferred_calls"`
}

// Format renders a human-readable per-symbol schema coverage summary.
func (r *CoverageReport) Format() string {
	if r == nil {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Schema coverage: %d/%d external symbols contracted (%d/%d calls), %d inferred symbols (%d calls)\n",
		r.ContractedSymbols, r.TotalSymbols, r.ContractedCalls, r.TotalCalls, r.InferredSymbols, r.InferredCalls)
	for _, e := range r.Entries {
		status := "inferred"
		if e.Contracted {
			status = "contract"
		}
		fmt.Fprintf(&sb, "  [%-8s] %s.%s (%s, %d call(s))\n", status, e.Package, e.Symbol, e.Kind, e.CallCount)
	}
	return sb.String()
}

// AnalyzeSchemaCoverage loads the packages matching patterns relative to
// workDir, builds the layered schema registry, and reports per-symbol external
// call coverage (which external calls matched a declared contract vs fell back
// to inference).
func AnalyzeSchemaCoverage(workDir string, patterns []string, cfg Config) (*CoverageReport, error) {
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

	return packageSchemaCoverageWithRegs(pkgs, pkgRegs, defaultReg), nil
}

// PackageSchemaCoverage inspects all external function and method calls in pkgs
// against reg and returns a deterministic per-symbol CoverageReport.
func PackageSchemaCoverage(pkgs []*loader.LoadedPackage, reg *schema.Registry) *CoverageReport {
	return packageSchemaCoverageWithRegs(pkgs, nil, reg)
}

func packageSchemaCoverageWithRegs(pkgs []*loader.LoadedPackage, pkgRegs map[*loader.LoadedPackage]*schema.Registry, defaultReg *schema.Registry) *CoverageReport {
	type covKey struct {
		pkg    string
		symbol string
		kind   string
	}
	type covAccum struct {
		entry           SymbolCoverageEntry
		contractedCalls int
		inferredCalls   int
		callerSet       map[string]struct{}
	}
	accums := make(map[covKey]*covAccum)

	record := func(pkgPath, symbol, kind string, contracted bool, caller string) {
		k := covKey{pkg: pkgPath, symbol: symbol, kind: kind}
		acc, exists := accums[k]
		if !exists {
			acc = &covAccum{
				entry: SymbolCoverageEntry{
					Package:    pkgPath,
					Symbol:     symbol,
					Kind:       kind,
					Contracted: contracted,
				},
				callerSet: make(map[string]struct{}),
			}
			accums[k] = acc
		}
		if contracted {
			acc.contractedCalls++
		} else {
			acc.inferredCalls++
			acc.entry.Contracted = false
		}
		acc.entry.CallCount++
		if caller != "" {
			acc.callerSet[caller] = struct{}{}
		}
	}

	type covBoundTarget struct {
		pkgPath    string
		symbol     string
		kind       string // "func" or "method"
		contracted bool
	}

	resolveBoundExpr := func(expr ast.Expr, info *types.Info, reg *schema.Registry) (covBoundTarget, bool) {
		e := unwrapCallParens(expr)
		if selExpr, ok := e.(*ast.SelectorExpr); ok {
			if sel, ok := info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
				rp, tn, ptr, c := resolveMethodCoverage(sel, selExpr.Sel.Name, reg)
				if rp != "" {
					sym := fmt.Sprintf("(%s).%s", tn, selExpr.Sel.Name)
					if ptr {
						sym = fmt.Sprintf("(*%s).%s", tn, selExpr.Sel.Name)
					}
					return covBoundTarget{pkgPath: rp, symbol: sym, kind: "method", contracted: c}, true
				}
			}
		}
		if fnObj := resolveCalleeFunc(e, info); fnObj != nil && fnObj.Pkg() != nil {
			if sig, ok := fnObj.Type().(*types.Signature); !ok || sig.Recv() == nil {
				calleePkg := fnObj.Pkg().Path()
				contracted := false
				if reg != nil {
					_, contracted = reg.LookupFunc(calleePkg, fnObj.Name())
				}
				return covBoundTarget{pkgPath: calleePkg, symbol: fnObj.Name(), kind: "func", contracted: contracted}, true
			}
		}
		return covBoundTarget{}, false
	}

	for _, pkg := range pkgs {
		if pkg == nil || pkg.Info == nil {
			continue
		}
		reg := defaultReg
		if pkgRegs != nil && pkgRegs[pkg] != nil {
			reg = pkgRegs[pkg]
		}
		if reg != nil && reg.ResolvePolicy(pkg.ImportPath, false).Mode == schema.PolicyDisabled {
			continue
		}
		depByPath := make(map[string]loader.DependencyInfo, len(pkg.Dependencies))
		for _, dep := range pkg.Dependencies {
			if dep.ImportPath != "" {
				depByPath[dep.ImportPath] = dep
			}
		}

		isExternal := func(targetPkg string) bool {
			if targetPkg == "" || targetPkg == pkg.ImportPath || targetPkg == ownPackagePath {
				return false
			}
			if pkg.ModulePath == "" {
				return true
			}
			if dep, ok := depByPath[targetPkg]; ok {
				if dep.Standard || dep.ModulePath == "" {
					return true
				}
				return dep.ModulePath != pkg.ModulePath
			}
			return targetPkg != pkg.ModulePath && !strings.HasPrefix(targetPkg, pkg.ModulePath+"/")
		}

		for _, file := range pkg.Files {
			if file == nil {
				continue
			}
			boundTargets := make(map[*types.Var]covBoundTarget)
			ast.Inspect(file, func(n ast.Node) bool {
				// Track local method-value, method-expr, and func-value bindings.
				switch st := n.(type) {
				case *ast.AssignStmt:
					if len(st.Lhs) == len(st.Rhs) {
						for i, lhs := range st.Lhs {
							ident, ok := unwrapCallParens(lhs).(*ast.Ident)
							if !ok || ident.Name == "_" {
								continue
							}
							v, ok := pkg.Info.ObjectOf(ident).(*types.Var)
							if !ok {
								continue
							}
							if bt, ok := resolveBoundExpr(st.Rhs[i], pkg.Info, reg); ok {
								boundTargets[v] = bt
							}
						}
					}
					return true
				case *ast.ValueSpec:
					if len(st.Names) == len(st.Values) {
						for i, ident := range st.Names {
							if ident == nil || ident.Name == "_" {
								continue
							}
							v, ok := pkg.Info.ObjectOf(ident).(*types.Var)
							if !ok {
								continue
							}
							if bt, ok := resolveBoundExpr(st.Values[i], pkg.Info, reg); ok {
								boundTargets[v] = bt
							}
						}
					}
					return true
				}

				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				caller := pkg.ImportPath
				if pkg.Fset != nil && call.Pos().IsValid() {
					pos := pkg.Fset.Position(call.Pos())
					if pos.IsValid() {
						caller = fmt.Sprintf("%s:%d", pos.Filename, pos.Line)
					}
				}

				fun := unwrapCallParens(call.Fun)
				// 1. Method call (`x.M(...)`) or method expression (`(*T).M(x, ...)`).
				if selExpr, ok := fun.(*ast.SelectorExpr); ok {
					if sel, ok := pkg.Info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
						recvPkg, recvTypeName, isPtr, contracted := resolveMethodCoverage(sel, selExpr.Sel.Name, reg)
						if isExternal(recvPkg) {
							sym := fmt.Sprintf("(%s).%s", recvTypeName, selExpr.Sel.Name)
							if isPtr {
								sym = fmt.Sprintf("(*%s).%s", recvTypeName, selExpr.Sel.Name)
							}
							record(recvPkg, sym, "method", contracted, caller)
						}
						return true
					}
				}

				// 2. Call through a bound method value, method expr, or func value.
				if ident, ok := fun.(*ast.Ident); ok {
					if v, ok := pkg.Info.ObjectOf(ident).(*types.Var); ok {
						if bt, hasBT := boundTargets[v]; hasBT && isExternal(bt.pkgPath) {
							record(bt.pkgPath, bt.symbol, bt.kind, bt.contracted, caller)
							return true
						}
					}
				}

				// 3. Package-level function call (including generic instantiations).
				fnObj := resolveCalleeFunc(fun, pkg.Info)
				if fnObj != nil && fnObj.Pkg() != nil {
					if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
						return true
					}
					calleePkg := fnObj.Pkg().Path()
					if isExternal(calleePkg) {
						contracted := false
						if reg != nil {
							_, contracted = reg.LookupFunc(calleePkg, fnObj.Name())
						}
						record(calleePkg, fnObj.Name(), "func", contracted, caller)
					}
				}
				return true
			})
		}
	}

	report := &CoverageReport{
		Entries: make([]SymbolCoverageEntry, 0, len(accums)),
	}
	for _, acc := range accums {
		if len(acc.callerSet) > 0 {
			callers := make([]string, 0, len(acc.callerSet))
			for c := range acc.callerSet {
				callers = append(callers, c)
			}
			sort.Strings(callers)
			acc.entry.Callers = callers
		}
		acc.entry.Contracted = acc.inferredCalls == 0 && acc.contractedCalls > 0
		report.Entries = append(report.Entries, acc.entry)
		report.TotalSymbols++
		report.TotalCalls += acc.entry.CallCount
		report.ContractedCalls += acc.contractedCalls
		report.InferredCalls += acc.inferredCalls
		if acc.entry.Contracted {
			report.ContractedSymbols++
		} else {
			report.InferredSymbols++
		}
	}
	sort.Slice(report.Entries, func(i, j int) bool {
		if report.Entries[i].Package != report.Entries[j].Package {
			return report.Entries[i].Package < report.Entries[j].Package
		}
		if report.Entries[i].Symbol != report.Entries[j].Symbol {
			return report.Entries[i].Symbol < report.Entries[j].Symbol
		}
		return report.Entries[i].Kind < report.Entries[j].Kind
	})
	return report
}

func unwrapCallParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func resolveCalleeFunc(fun ast.Expr, info *types.Info) *types.Func {
	fun = unwrapCallParens(fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = unwrapCallParens(f.X)
	case *ast.IndexListExpr:
		fun = unwrapCallParens(f.X)
	}
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if fnObj, ok := info.ObjectOf(f.Sel).(*types.Func); ok {
			return fnObj
		}
	case *ast.Ident:
		if fnObj, ok := info.ObjectOf(f).(*types.Func); ok {
			return fnObj
		}
	}
	return nil
}

func resolveMethodCoverage(sel *types.Selection, methodName string, reg *schema.Registry) (pkgPath, typeName string, isPtr, contracted bool) {
	recvType := sel.Recv()
	unaliased := types.Unalias(recvType)
	// Named interfaces (e.g. io.Closer, net.Conn) retain their interface identity.
	if named, ok := unaliased.(*types.Named); ok {
		if _, isIface := named.Underlying().(*types.Interface); isIface {
			if obj := named.Obj(); obj != nil && obj.Pkg() != nil {
				pkgPath = obj.Pkg().Path()
				typeName = obj.Name()
				if reg != nil {
					if _, ok := reg.LookupMethod(pkgPath, typeName, false, methodName); ok {
						return pkgPath, typeName, false, true
					}
				}
				// Check embedded interface declaring the method (e.g. io.ReadCloser -> io.Closer.Close,
				// or LocalStream embedding external ext.Runner).
				if fnObj, ok := sel.Obj().(*types.Func); ok {
					if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
						if p, tn, ptr := namedRecvInfo(msig.Recv().Type()); p != "" {
							if reg != nil {
								if _, ok := reg.LookupMethod(p, tn, ptr, methodName); ok {
									return p, tn, ptr, true
								}
							}
							if p != pkgPath {
								return p, tn, ptr, false
							}
						}
					}
				}
				return pkgPath, typeName, false, false
			}
		}
	}

	// For concrete types, canonicalize to the declaring method's receiver type
	// so embedded external methods (e.g. Wrapper{ *ext.Client }.Extra()) attribute
	// to ext.(*Client).Extra even when uncontracted, and value/pointer call sites
	// merge into a single canonical method symbol.
	if fnObj, ok := sel.Obj().(*types.Func); ok {
		if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
			if p, tn, ptr := namedRecvInfo(msig.Recv().Type()); p != "" {
				if reg != nil {
					if _, ok := reg.LookupMethod(p, tn, ptr, methodName); ok {
						return p, tn, ptr, true
					}
					// Also check if the wrapper type itself has an explicit method entry.
					if rp, rtn, rptr := namedRecvInfo(recvType); rp != "" {
						if _, ok := reg.LookupMethod(rp, rtn, rptr, methodName); ok {
							return rp, rtn, rptr, true
						}
					}
				}
				return p, tn, ptr, false
			}
		}
	}
	if p, tn, ptr := namedRecvInfo(recvType); p != "" {
		if reg != nil {
			if _, ok := reg.LookupMethod(p, tn, ptr, methodName); ok {
				return p, tn, ptr, true
			}
		}
		return p, tn, ptr, false
	}
	return "", "", false, false
}

func namedRecvInfo(t types.Type) (pkgPath, typeName string, isPtr bool) {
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
