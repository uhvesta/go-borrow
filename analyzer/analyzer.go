// Package analyzer provides a high-level, embeddable borrow-checking pipeline
// built exclusively on the Go standard library and local go-borrow packages.
package analyzer

import (
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/ir"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

const schemaPackagePath = "github.com/uhvesta/go-borrow/schema"

// AuthorSchemaSet groups author-shipped Tier-3 schema files belonging to a
// single Go module (e.g. discovered via Bazel's go_borrow_schemas.go_module).
type AuthorSchemaSet struct {
	Module string
	Files  []string
}

// PackageSchemaSet groups package-local Tier-3 schema files belonging to a
// single Go package import path (e.g. attached via a Bazel target's data attr).
type PackageSchemaSet struct {
	ImportPath string
	Files      []string
}

// Config controls how CheckPackages, CheckLoaded, and BuildRegistry discover
// schemas and evaluate borrow-checking diagnostics.
type Config struct {
	// StrictDrops reports E008 errors when must_drop resources exit scope
	// without being dropped.
	StrictDrops bool

	// SchemaPaths lists explicit .borrow.toml/.borrow.yaml/.borrow.yml files
	// or directories (loaded recursively) applied with highest precedence.
	SchemaPaths []string

	// ExtraSchemaPaths lists additional community/third-party schema files or
	// directories loaded after producer locking with [[policies]] ignored and
	// before SchemaPaths.
	ExtraSchemaPaths []string

	// AuthorSchemaSets lists module-scoped author-shipped Tier-3 schema files
	// loaded before producer locking with [[policies]] ignored.
	AuthorSchemaSets []AuthorSchemaSet

	// PackageSchemaSets lists package-scoped author-shipped Tier-3 schema files
	// loaded before producer locking with [[policies]] ignored.
	PackageSchemaSets []PackageSchemaSet

	// NoAutoSchema disables automatic discovery of consumer workspace schemas
	// (Tier 4: workDir and workDir/.borrow/). Producer contracts (Tiers 1–3:
	// built-in stdlib, inline //borrow: directives, and author-shipped package
	// schemas) always load.
	NoAutoSchema bool

	// DumpIR records whether callers intend to inspect the lowered CFG IR
	// returned in PackageResult.Functions.
	DumpIR bool
}

// PackageResult holds the lowered IR functions and borrow-checking diagnostics
// for a single analyzed Go package.
type PackageResult struct {
	ImportPath  string
	Fset        *token.FileSet
	Functions   []*ir.Function
	Diagnostics []borrowck.Diagnostic
}

// BuildRegistry constructs the 5-tier layered ownership schema registry:
//
//  1. Built-in stdlib.borrow.toml (producer-locked)
//  2. Inline //borrow: directives extracted from imported dependencies and target packages (producer-locked)
//  3. Author-shipped *.borrow.{toml,yaml,yml} in imported dependency and target package directories
//     (scoped to the package's own Go module; [[policies]] rules are ignored; producer-locked)
//  4. Consumer workspace schemas (workDir and workDir/.borrow/ recursively;
//     may annotate unannotated symbols/packages and define [[policies]], but cannot
//     override producer-defined symbols from Tiers 1–3)
//  5. Explicit cfg.SchemaPaths (files or recursive directories; may annotate unannotated
//     symbols/packages, override Tier 4 consumer entries, and define [[policies]],
//     but cannot override producer-defined symbols from Tiers 1–3)
//
// Producer contracts (Tiers 1–3) always load. When cfg.NoAutoSchema is true,
// only Tier 4 (workspace schema discovery) is skipped.
func BuildRegistry(workDir string, pkgs []*loader.LoadedPackage, cfg Config) (*schema.Registry, error) {
	baseReg, workspaceRoot, absWorkDir, err := buildBaseRegistry(workDir, pkgs, cfg)
	if err != nil {
		return nil, err
	}
	consumerOpts := schema.LoadOptions{
		ForbidOverrideLocked: true,
	}
	if !cfg.NoAutoSchema {
		for _, nestedParent := range commonNestedBorrowDirs(workspaceRoot, absWorkDir, pkgs) {
			if err := baseReg.DiscoverDirRecursiveWithOptions(filepath.Join(nestedParent, ".borrow"), consumerOpts); err != nil {
				return nil, fmt.Errorf("analyzer: load .borrow schema dir: %w", err)
			}
		}
	}
	if err := loadExplicitSchemas(baseReg, cfg.SchemaPaths, consumerOpts); err != nil {
		return nil, err
	}
	return baseReg, nil
}

// buildPackageRegistries constructs per-package registries so nested .borrow/
// directories under one subtree (e.g. subA/.borrow/) only apply to packages
// inside that subtree and never leak to sibling packages (e.g. subB/) or via CWD.
func buildPackageRegistries(workDir string, pkgs []*loader.LoadedPackage, cfg Config) (map[*loader.LoadedPackage]*schema.Registry, *schema.Registry, error) {
	baseReg, workspaceRoot, _, err := buildBaseRegistry(workDir, pkgs, cfg)
	if err != nil {
		return nil, nil, err
	}
	consumerOpts := schema.LoadOptions{
		ForbidOverrideLocked: true,
	}

	rootFinal := baseReg.Clone()
	if err := loadExplicitSchemas(rootFinal, cfg.SchemaPaths, consumerOpts); err != nil {
		return nil, nil, err
	}

	byPkg := make(map[*loader.LoadedPackage]*schema.Registry, len(pkgs))
	cache := make(map[string]*schema.Registry)

	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		if cfg.NoAutoSchema {
			byPkg[pkg] = rootFinal
			continue
		}
		nested := nestedBorrowDirsForPkg(workspaceRoot, pkg.Dir)
		if len(nested) == 0 {
			byPkg[pkg] = rootFinal
			continue
		}
		key := strings.Join(nested, "\x00")
		if cached, ok := cache[key]; ok {
			byPkg[pkg] = cached
			continue
		}
		pkgReg := baseReg.Clone()
		for _, parentDir := range nested {
			if err := pkgReg.DiscoverDirRecursiveWithOptions(filepath.Join(parentDir, ".borrow"), consumerOpts); err != nil {
				return nil, nil, fmt.Errorf("analyzer: load .borrow schema dir: %w", err)
			}
		}
		if err := loadExplicitSchemas(pkgReg, cfg.SchemaPaths, consumerOpts); err != nil {
			return nil, nil, err
		}
		cache[key] = pkgReg
		byPkg[pkg] = pkgReg
	}
	return byPkg, rootFinal, nil
}

func loadExplicitSchemas(reg *schema.Registry, schemaPaths []string, opts schema.LoadOptions) error {
	for _, sp := range schemaPaths {
		info, err := os.Stat(sp)
		if err != nil {
			return fmt.Errorf("analyzer: stat schema %q: %w", sp, err)
		}
		if info.IsDir() {
			if err := reg.LoadDirRecursiveWithOptions(sp, opts); err != nil {
				return fmt.Errorf("analyzer: load schema dir %q: %w", sp, err)
			}
		} else {
			if err := reg.LoadFileWithOptions(sp, opts); err != nil {
				return fmt.Errorf("analyzer: load schema file %q: %w", sp, err)
			}
		}
	}
	return nil
}

func buildBaseRegistry(workDir string, pkgs []*loader.LoadedPackage, cfg Config) (*schema.Registry, string, string, error) {
	// Tier 1: Built-in standard library ownership schema.
	reg, err := schema.DefaultRegistry()
	if err != nil {
		return nil, "", "", fmt.Errorf("analyzer: load stdlib schema: %w", err)
	}

	// Build module ownership maps across target packages and dependencies so
	// dependency schema scoping enforces exact Go module boundaries (including
	// separately versioned nested modules).
	pkgModules := make(map[string]string)
	moduleSet := make(map[string]struct{})
	recordPkgModule := func(importPath, modPath string) {
		if importPath != "" && modPath != "" {
			if _, exists := pkgModules[importPath]; !exists {
				pkgModules[importPath] = modPath
			}
		}
		if modPath != "" {
			moduleSet[modPath] = struct{}{}
		}
	}
	targetPaths := make(map[string]struct{}, len(pkgs))
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		if pkg.ImportPath != "" {
			targetPaths[pkg.ImportPath] = struct{}{}
		}
		recordPkgModule(pkg.ImportPath, pkg.ModulePath)
		for _, dep := range pkg.Dependencies {
			if dep.Standard {
				if dep.ImportPath != "" {
					pkgModules[dep.ImportPath] = ""
				}
				continue
			}
			recordPkgModule(dep.ImportPath, dep.ModulePath)
		}
	}
	otherModules := make([]string, 0, len(moduleSet))
	for m := range moduleSet {
		otherModules = append(otherModules, m)
	}
	sort.Strings(otherModules)
	lookupPkgModule := func(pkgPath string) (string, bool) {
		mod, ok := pkgModules[pkgPath]
		return mod, ok
	}

	// Tier 2: Inline //borrow: directives from imported dependencies first,
	// then from target packages. Discovering dependency declarations here
	// ensures inline contracts still take effect when checking only the caller.
	recordDirectiveOrigins := func(fset *token.FileSet, pkgPath string, dirs []ir.InlineDirective) {
		for _, d := range dirs {
			loc := fmt.Sprintf("inline //borrow: in package %q", pkgPath)
			if fset != nil && d.Pos.IsValid() {
				pos := fset.Position(d.Pos)
				if pos.IsValid() {
					loc = fmt.Sprintf("inline //borrow: at %s:%d", pos.Filename, pos.Line)
				}
			}
			reg.SetSymbolOrigin(d.Kind, pkgPath, d.Symbol, loc)
		}
	}

	type depWithFset struct {
		dep  loader.DependencyInfo
		fset *token.FileSet
	}
	depByPath := make(map[string]depWithFset)
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		for _, dep := range pkg.Dependencies {
			if dep.Standard || dep.ImportPath == "" || len(dep.Files) == 0 {
				continue
			}
			if _, isTarget := targetPaths[dep.ImportPath]; isTarget {
				continue
			}
			if _, seen := depByPath[dep.ImportPath]; !seen {
				depByPath[dep.ImportPath] = depWithFset{dep: dep, fset: pkg.Fset}
			}
		}
	}
	depPaths := make([]string, 0, len(depByPath))
	for p := range depByPath {
		depPaths = append(depPaths, p)
	}
	sort.Strings(depPaths)
	for _, p := range depPaths {
		entry := depByPath[p]
		if err := ir.ExtractDirectives(entry.dep.ImportPath, entry.dep.Files, reg); err != nil {
			return nil, "", "", fmt.Errorf("analyzer: extract directives for dependency %q: %w", entry.dep.ImportPath, err)
		}
		if dirs, err := ir.ScanDirectives(entry.dep.ImportPath, entry.dep.Files); err == nil {
			recordDirectiveOrigins(entry.fset, entry.dep.ImportPath, dirs)
		}
	}
	seenTargetDirectives := make(map[string]struct{}, len(pkgs))
	for _, pkg := range pkgs {
		if pkg == nil || len(pkg.Files) == 0 {
			continue
		}
		if pkg.ImportPath != "" {
			if _, seen := seenTargetDirectives[pkg.ImportPath]; seen {
				continue
			}
			seenTargetDirectives[pkg.ImportPath] = struct{}{}
		}
		if err := ir.ExtractDirectives(pkg.ImportPath, pkg.Files, reg); err != nil {
			return nil, "", "", fmt.Errorf("analyzer: extract directives for %q: %w", pkg.ImportPath, err)
		}
		if dirs, err := ir.ScanDirectives(pkg.ImportPath, pkg.Files); err == nil {
			recordDirectiveOrigins(pkg.Fset, pkg.ImportPath, dirs)
		}
	}

	// Tier 3: Producer-shipped package schemas (always loaded, even with -no-auto-schema).
	var absWorkDir string
	if workDir != "" {
		absWorkDir, err = canonicalPath(workDir)
		if err != nil {
			return nil, "", "", fmt.Errorf("analyzer: resolve dir %q: %w", workDir, err)
		}
	}
	workspaceRoot := resolveWorkspaceRoot(absWorkDir, pkgs)

	seenDirs := make(map[string]struct{})
	discoverWithOpts := func(dir, importPath string, opts schema.LoadOptions) error {
		if dir == "" {
			return nil
		}
		clean := canonicalPathOrClean(dir)
		if _, ok := seenDirs[clean]; ok {
			return nil
		}
		seenDirs[clean] = struct{}{}
		if importPath == schemaPackagePath {
			// schema/stdlib.borrow.toml is already loaded in Tier 1 via
			// schema.DefaultRegistry(); skip it during Tier 3 package
			// discovery while still loading any other package schemas.
			return discoverDirExcluding(reg, clean, "stdlib.borrow.toml", opts)
		}
		return reg.DiscoverDirWithOptions(clean, opts)
	}

	// Tier 3a: Author-shipped schemas in imported dependency directories.
	// Scoped to the dependency's own Go module; [[policies]] are ignored.
	type depSchemaDir struct {
		dir        string
		importPath string
		opts       schema.LoadOptions
	}
	depDirMap := make(map[string]depSchemaDir)
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		for _, dep := range pkg.Dependencies {
			if dep.Standard || dep.Dir == "" {
				continue
			}
			clean := canonicalPathOrClean(dep.Dir)
			if _, exists := depDirMap[clean]; exists {
				continue
			}
			depDirMap[clean] = depSchemaDir{
				dir:        clean,
				importPath: dep.ImportPath,
				opts: schema.LoadOptions{
					AllowedModule:    dep.ModulePath,
					AllowedModuleDir: dep.ModuleDir,
					AllowedPackage:   dep.ImportPath,
					PackageModule:    lookupPkgModule,
					OtherModules:     otherModules,
					SkipOutOfModule:  workspaceRoot != "" && clean == workspaceRoot,
					IgnorePolicies:   true,
				},
			}
		}
		// Backwards compatibility for callers that populate ImportDirs
		// directly without Dependencies.
		for _, impDir := range pkg.ImportDirs {
			if impDir == "" {
				continue
			}
			clean := canonicalPathOrClean(impDir)
			if workspaceRoot != "" && clean == workspaceRoot {
				continue
			}
			if _, exists := depDirMap[clean]; exists {
				continue
			}
			depDirMap[clean] = depSchemaDir{
				dir: clean,
				opts: schema.LoadOptions{
					IgnorePolicies: true,
				},
			}
		}
	}
	sortedDepDirs := make([]string, 0, len(depDirMap))
	for d := range depDirMap {
		sortedDepDirs = append(sortedDepDirs, d)
	}
	sort.Strings(sortedDepDirs)
	for _, d := range sortedDepDirs {
		entry := depDirMap[d]
		if err := discoverWithOpts(entry.dir, entry.importPath, entry.opts); err != nil {
			return nil, "", "", fmt.Errorf("analyzer: load author schema in %q: %w", entry.dir, err)
		}
	}

	// Tier 3b: Author-shipped schemas in target package directories.
	// Even when invoked from inside a package directory (including at the
	// module root), producer annotations scoped to the package's own module
	// always load and are locked before Tier 4 consumer workspace discovery.
	for _, pkg := range pkgs {
		if pkg == nil || pkg.Dir == "" {
			continue
		}
		clean := canonicalPathOrClean(pkg.Dir)
		opts := schema.LoadOptions{
			AllowedModule:    pkg.ModulePath,
			AllowedModuleDir: pkg.ModuleDir,
			AllowedPackage:   pkg.ImportPath,
			PackageModule:    lookupPkgModule,
			OtherModules:     otherModules,
			SkipOutOfModule:  workspaceRoot != "" && clean == workspaceRoot,
			IgnorePolicies:   true,
		}
		if err := discoverWithOpts(clean, pkg.ImportPath, opts); err != nil {
			return nil, "", "", fmt.Errorf("analyzer: load package schema in %q: %w", pkg.Dir, err)
		}
	}

	// Tier 3c: Explicit module-scoped author schema sets (e.g. from Bazel
	// go_borrow_schemas.go_module). Loaded before locking with [[policies]]
	// ignored and scoped to each set's real Go module path.
	if len(cfg.AuthorSchemaSets) > 0 {
		authorModSet := make(map[string]struct{}, len(cfg.AuthorSchemaSets))
		for _, set := range cfg.AuthorSchemaSets {
			if set.Module != "" {
				authorModSet[set.Module] = struct{}{}
			}
		}
		authorModules := make([]string, 0, len(authorModSet))
		for m := range authorModSet {
			authorModules = append(authorModules, m)
		}
		sort.Strings(authorModules)

		for _, set := range cfg.AuthorSchemaSets {
			if len(set.Files) == 0 {
				continue
			}
			opts := schema.LoadOptions{
				AllowedModule:  set.Module,
				OtherModules:   authorModules,
				IgnorePolicies: true,
			}
			files := append([]string(nil), set.Files...)
			sort.Strings(files)
			for _, f := range files {
				if set.Module == schemaPackagePath && filepath.Base(f) == "stdlib.borrow.toml" {
					continue
				}
				if err := reg.LoadFileWithOptions(f, opts); err != nil {
					return nil, "", "", fmt.Errorf("analyzer: load author schema %q for module %q: %w", f, set.Module, err)
				}
			}
		}
	}

	// Tier 3d: Explicit package-scoped author schema sets (e.g. from a Bazel
	// target's data attribute). Loaded before locking with [[policies]] ignored.
	for _, ps := range cfg.PackageSchemaSets {
		if len(ps.Files) == 0 {
			continue
		}
		opts := schema.LoadOptions{
			AllowedPackage: ps.ImportPath,
			IgnorePolicies: true,
		}
		files := append([]string(nil), ps.Files...)
		sort.Strings(files)
		for _, f := range files {
			if ps.ImportPath == schemaPackagePath && filepath.Base(f) == "stdlib.borrow.toml" {
				continue
			}
			if err := reg.LoadFileWithOptions(f, opts); err != nil {
				return nil, "", "", fmt.Errorf("analyzer: load package schema %q for %q: %w", f, ps.ImportPath, err)
			}
		}
	}

	// Lock all producer-defined symbols (Tiers 1–3: built-in stdlib, inline
	// //borrow: directives, and author-shipped package schemas) so consumer
	// workspace schemas and explicit -schema overlays cannot weaken or override
	// contracts declared by the producer. Consumers can still annotate
	// unannotated symbols/packages, layer their own consumer schemas, and
	// configure [[policies]].
	reg.LockExisting()
	if len(cfg.ExtraSchemaPaths) > 0 {
		extraOpts := schema.LoadOptions{
			ForbidOverrideLocked: true,
			IgnorePolicies:       true,
		}
		if err := loadExplicitSchemas(reg, cfg.ExtraSchemaPaths, extraOpts); err != nil {
			return nil, "", "", err
		}
	}
	consumerOpts := schema.LoadOptions{
		ForbidOverrideLocked: true,
	}

	if !cfg.NoAutoSchema && workspaceRoot != "" {
		// Tier 4 (root): Consumer workspace schemas at the stable module root
		// (workspaceRoot and workspaceRoot/.borrow/ recursively). Nested
		// .borrow/ directories are layered per package by buildPackageRegistries
		// so one subtree's policy never leaks to sibling packages.
		if err := reg.DiscoverDirWithOptions(workspaceRoot, consumerOpts); err != nil {
			return nil, "", "", fmt.Errorf("analyzer: load workspace schema in %q: %w", workspaceRoot, err)
		}
		if err := reg.DiscoverDirRecursiveWithOptions(filepath.Join(workspaceRoot, ".borrow"), consumerOpts); err != nil {
			return nil, "", "", fmt.Errorf("analyzer: load .borrow schema dir: %w", err)
		}
	}

	return reg, workspaceRoot, absWorkDir, nil
}

// CheckPackage lowers a loaded Go package to CFG IR and runs the borrow checker
// over every function in the package, enforcing any path-based policy rules
// registered in reg.
func CheckPackage(pkg *loader.LoadedPackage, reg *schema.Registry, opts borrowck.Options) PackageResult {
	if pkg == nil {
		return PackageResult{}
	}

	pol := reg.ResolvePolicy(pkg.ImportPath, opts.StrictDrops)
	if pol.Mode == schema.PolicyDisabled {
		return PackageResult{
			ImportPath: pkg.ImportPath,
			Fset:       pkg.Fset,
		}
	}

	diags := CheckPolicy(pkg, reg, pol)

	effOpts := opts
	effOpts.StrictDrops = pol.StrictDrops
	var depGenericReqs map[string]*ir.GenericFuncReqs
	for _, dep := range pkg.Dependencies {
		if dep.Standard || dep.Info == nil || len(dep.Files) == 0 {
			continue
		}
		if dep.ImportPath == "github.com/uhvesta/go-borrow/own" {
			continue
		}
		depReqs := ir.AnalyzePackageGenericReqsByKey(dep.Fset, dep.Files, dep.Info, reg, depGenericReqs)
		if len(depReqs) > 0 {
			if depGenericReqs == nil {
				depGenericReqs = make(map[string]*ir.GenericFuncReqs, len(depReqs))
			}
			for k, v := range depReqs {
				depGenericReqs[k] = v
			}
		}
	}
	fns := ir.BuildPackageResolvedWithDeps(pkg.Fset, pkg.Files, pkg.Info, reg, depGenericReqs)
	for _, fn := range fns {
		diags = append(diags, borrowck.CheckFunction(fn, effOpts)...)
	}

	if pol.Severity == schema.SeverityWarning {
		for i := range diags {
			// Irreversible inline_directives = "forbid" (E015) cannot be
			// weakened to a non-fatal warning by narrower rollout rules.
			if diags[i].Code == borrowck.ErrForbiddenInlineDirective && pol.InlineDirectives == schema.LintForbid {
				continue
			}
			diags[i].Severity = "warning"
		}
	}

	return PackageResult{
		ImportPath:  pkg.ImportPath,
		Fset:        pkg.Fset,
		Functions:   fns,
		Diagnostics: diags,
	}
}

// CheckPackages loads the packages matching patterns relative to workDir,
// builds the 5-tier schema registry, and borrow-checks each loaded package.
func CheckPackages(workDir string, patterns []string, cfg Config) ([]PackageResult, error) {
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

	opts := borrowck.Options{
		StrictDrops: cfg.StrictDrops,
	}

	results := make([]PackageResult, 0, len(pkgs))
	for _, pkg := range pkgs {
		reg := pkgRegs[pkg]
		if reg == nil {
			reg = defaultReg
		}
		results = append(results, CheckPackage(pkg, reg, opts))
	}
	return results, nil
}

// CheckLoaded builds the layered schema registry for already-loaded packages
// (such as packages loaded via loader.LoadManifest without invoking `go list`)
// with workspace auto-discovery disabled, and borrow-checks each package.
func CheckLoaded(pkgs []*loader.LoadedPackage, cfg Config) ([]PackageResult, error) {
	cfg.NoAutoSchema = true
	pkgRegs, defaultReg, err := buildPackageRegistries("", pkgs, cfg)
	if err != nil {
		return nil, err
	}

	opts := borrowck.Options{
		StrictDrops: cfg.StrictDrops,
	}

	results := make([]PackageResult, 0, len(pkgs))
	for _, pkg := range pkgs {
		if pkg == nil {
			continue
		}
		reg := pkgRegs[pkg]
		if reg == nil {
			reg = defaultReg
		}
		results = append(results, CheckPackage(pkg, reg, opts))
	}
	return results, nil
}

func discoverDirExcluding(reg *schema.Registry, dir, excludeName string, opts schema.LoadOptions) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading schema directory %q: %w", dir, err)
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == excludeName {
			continue
		}
		name := entry.Name()
		if name == "borrow.toml" || name == "borrow.yaml" || name == "borrow.yml" ||
			strings.HasSuffix(name, ".borrow.toml") ||
			strings.HasSuffix(name, ".borrow.yaml") ||
			strings.HasSuffix(name, ".borrow.yml") {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := reg.LoadFileWithOptions(p, opts); err != nil {
			return err
		}
	}
	return nil
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath), nil
	}
	return filepath.Clean(abs), nil
}

func canonicalPathOrClean(p string) string {
	if p == "" {
		return ""
	}
	if c, err := canonicalPath(p); err == nil {
		return c
	}
	return filepath.Clean(p)
}

func resolveWorkspaceRoot(absWorkDir string, pkgs []*loader.LoadedPackage) string {
	if absWorkDir == "" {
		return ""
	}
	cleanWork := canonicalPathOrClean(absWorkDir)
	for _, pkg := range pkgs {
		if pkg == nil || !pkg.ModuleMain || pkg.ModuleDir == "" {
			continue
		}
		modDir := canonicalPathOrClean(pkg.ModuleDir)
		if isDirAncestorOrEqual(modDir, cleanWork) {
			return modDir
		}
	}
	cur := cleanWork
	for {
		if info, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil && !info.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return cleanWork
}

func isDirAncestorOrEqual(ancestor, child string) bool {
	if ancestor == child {
		return true
	}
	rel, err := filepath.Rel(ancestor, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// nestedBorrowDirsForPkg returns every directory strictly below workspaceRoot
// along pkgDir's ancestor chain (top-down) that contains a `.borrow` directory.
func nestedBorrowDirsForPkg(workspaceRoot, pkgDir string) []string {
	if workspaceRoot == "" || pkgDir == "" {
		return nil
	}
	cleanRoot := canonicalPathOrClean(workspaceRoot)
	cleanPkg := canonicalPathOrClean(pkgDir)
	if !isDirAncestorOrEqual(cleanRoot, cleanPkg) || cleanPkg == cleanRoot {
		return nil
	}
	var dirs []string
	cur := cleanPkg
	for cur != cleanRoot {
		if info, err := os.Stat(filepath.Join(cur, ".borrow")); err == nil && info.IsDir() {
			dirs = append(dirs, cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// Reverse to top-down order so shallower ancestors load before deeper ones.
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}
	return dirs
}

// commonNestedBorrowDirs returns nested .borrow/ parent directories strictly
// below workspaceRoot that are ancestors of ALL pkgs (or absWorkDir if pkgs is empty).
func commonNestedBorrowDirs(workspaceRoot, absWorkDir string, pkgs []*loader.LoadedPackage) []string {
	if workspaceRoot == "" {
		return nil
	}
	var pkgDirs []string
	for _, pkg := range pkgs {
		if pkg != nil && pkg.Dir != "" {
			pkgDirs = append(pkgDirs, pkg.Dir)
		}
	}
	if len(pkgDirs) == 0 {
		return nestedBorrowDirsForPkg(workspaceRoot, absWorkDir)
	}
	common := nestedBorrowDirsForPkg(workspaceRoot, pkgDirs[0])
	if len(common) == 0 {
		return nil
	}
	for _, d := range pkgDirs[1:] {
		other := nestedBorrowDirsForPkg(workspaceRoot, d)
		otherSet := make(map[string]bool, len(other))
		for _, o := range other {
			otherSet[o] = true
		}
		var filtered []string
		for _, c := range common {
			if otherSet[c] {
				filtered = append(filtered, c)
			}
		}
		common = filtered
		if len(common) == 0 {
			return nil
		}
	}
	return common
}
