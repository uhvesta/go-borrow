// Package analyzer provides a high-level, embeddable borrow-checking pipeline
// built exclusively on the Go standard library and local go-borrow packages.
package analyzer

import (
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"sort"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/ir"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

// Config controls how CheckPackages and BuildRegistry discover schemas and
// evaluate borrow-checking diagnostics.
type Config struct {
	// StrictDrops reports E008 errors when must_drop resources exit scope
	// without being dropped.
	StrictDrops bool

	// SchemaPaths lists explicit .borrow.toml/.borrow.yaml/.borrow.yml files
	// or directories (loaded recursively) applied with highest precedence.
	SchemaPaths []string

	// NoAutoSchema disables automatic discovery of author-shipped package
	// schemas and consumer workspace schemas (tiers 3 and 4).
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
//  1. Built-in stdlib.borrow.toml
//  2. Inline //borrow: directives extracted from imported dependencies and target packages
//  3. Author-shipped *.borrow.{toml,yaml,yml} in imported dependency and target package directories
//     (scoped to the package's own Go module; [[policies]] rules are ignored)
//  4. Consumer workspace schemas (workDir and workDir/.borrow/ recursively;
//     may annotate any package, override dependencies, and define [[policies]])
//  5. Explicit cfg.SchemaPaths (files or recursive directories; unrestricted)
//
// Later tiers override earlier tiers on a per-symbol basis. When
// cfg.NoAutoSchema is true, tiers 3 and 4 are skipped.
func BuildRegistry(workDir string, pkgs []*loader.LoadedPackage, cfg Config) (*schema.Registry, error) {
	// Tier 1: Built-in standard library ownership schema.
	reg, err := schema.DefaultRegistry()
	if err != nil {
		return nil, fmt.Errorf("analyzer: load stdlib schema: %w", err)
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
	depByPath := make(map[string]loader.DependencyInfo)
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
				depByPath[dep.ImportPath] = dep
			}
		}
	}
	depPaths := make([]string, 0, len(depByPath))
	for p := range depByPath {
		depPaths = append(depPaths, p)
	}
	sort.Strings(depPaths)
	for _, p := range depPaths {
		dep := depByPath[p]
		if err := ir.ExtractDirectives(dep.ImportPath, dep.Files, reg); err != nil {
			return nil, fmt.Errorf("analyzer: extract directives for dependency %q: %w", dep.ImportPath, err)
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
			return nil, fmt.Errorf("analyzer: extract directives for %q: %w", pkg.ImportPath, err)
		}
	}

	if !cfg.NoAutoSchema {
		var absWorkDir string
		if workDir != "" {
			absWorkDir, err = filepath.Abs(workDir)
			if err != nil {
				return nil, fmt.Errorf("analyzer: resolve dir %q: %w", workDir, err)
			}
			absWorkDir = filepath.Clean(absWorkDir)
		}

		seenDirs := make(map[string]struct{})
		discoverWithOpts := func(dir string, opts schema.LoadOptions) error {
			if dir == "" {
				return nil
			}
			clean := filepath.Clean(dir)
			if _, ok := seenDirs[clean]; ok {
				return nil
			}
			seenDirs[clean] = struct{}{}
			return reg.DiscoverDirWithOptions(clean, opts)
		}

		// Tier 3a: Author-shipped schemas in imported dependency directories.
		// Scoped to the dependency's own Go module; [[policies]] are ignored.
		type depSchemaDir struct {
			dir  string
			opts schema.LoadOptions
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
				clean := filepath.Clean(dep.Dir)
				if absWorkDir != "" && clean == absWorkDir {
					continue
				}
				if _, exists := depDirMap[clean]; exists {
					continue
				}
				depDirMap[clean] = depSchemaDir{
					dir: clean,
					opts: schema.LoadOptions{
						AllowedModule:    dep.ModulePath,
						AllowedModuleDir: dep.ModuleDir,
						AllowedPackage:   dep.ImportPath,
						PackageModule:    lookupPkgModule,
						OtherModules:     otherModules,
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
				clean := filepath.Clean(impDir)
				if absWorkDir != "" && clean == absWorkDir {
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
			if err := discoverWithOpts(entry.dir, entry.opts); err != nil {
				return nil, fmt.Errorf("analyzer: load author schema in %q: %w", entry.dir, err)
			}
		}

		// Tier 3b: Author-shipped schemas in target package directories
		// (excluding absWorkDir, which is loaded with workspace privileges in Tier 4).
		for _, pkg := range pkgs {
			if pkg == nil || pkg.Dir == "" {
				continue
			}
			clean := filepath.Clean(pkg.Dir)
			if absWorkDir != "" && clean == absWorkDir {
				continue
			}
			opts := schema.LoadOptions{
				AllowedModule:    pkg.ModulePath,
				AllowedModuleDir: pkg.ModuleDir,
				AllowedPackage:   pkg.ImportPath,
				PackageModule:    lookupPkgModule,
				OtherModules:     otherModules,
				IgnorePolicies:   true,
			}
			if err := discoverWithOpts(clean, opts); err != nil {
				return nil, fmt.Errorf("analyzer: load package schema in %q: %w", pkg.Dir, err)
			}
		}

		// Tier 4: Consumer workspace schemas (workDir and workDir/.borrow/ recursively).
		// Workspace schemas may annotate any package, override dependency schemas,
		// and set [[policies]].
		if absWorkDir != "" {
			if err := discoverWithOpts(absWorkDir, schema.LoadOptions{}); err != nil {
				return nil, fmt.Errorf("analyzer: load workspace schema in %q: %w", absWorkDir, err)
			}
			if err := reg.DiscoverDirRecursive(filepath.Join(absWorkDir, ".borrow")); err != nil {
				return nil, fmt.Errorf("analyzer: load .borrow schema dir: %w", err)
			}
		}
	}

	// Tier 5: Explicit schema paths (files or recursive directories).
	for _, sp := range cfg.SchemaPaths {
		info, err := os.Stat(sp)
		if err != nil {
			return nil, fmt.Errorf("analyzer: stat schema %q: %w", sp, err)
		}
		if info.IsDir() {
			if err := reg.LoadDirRecursive(sp); err != nil {
				return nil, fmt.Errorf("analyzer: load schema dir %q: %w", sp, err)
			}
		} else {
			if err := reg.LoadFile(sp); err != nil {
				return nil, fmt.Errorf("analyzer: load schema file %q: %w", sp, err)
			}
		}
	}

	return reg, nil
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
	fns := ir.BuildPackage(pkg.Fset, pkg.Files, pkg.Info, reg)
	for _, fn := range fns {
		diags = append(diags, borrowck.CheckFunction(fn, effOpts)...)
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
	absWorkDir, err := filepath.Abs(workDir)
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

	reg, err := BuildRegistry(absWorkDir, pkgs, cfg)
	if err != nil {
		return nil, err
	}

	opts := borrowck.Options{
		StrictDrops: cfg.StrictDrops,
	}

	results := make([]PackageResult, 0, len(pkgs))
	for _, pkg := range pkgs {
		results = append(results, CheckPackage(pkg, reg, opts))
	}
	return results, nil
}
