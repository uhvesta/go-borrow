// Package loader loads and type-checks Go packages using only the Go standard
// library. It supports Go generics, local workspace dependencies, and standard
// library imports without external tooling dependencies.
package loader

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// DependencyInfo describes an imported dependency package discovered while
// loading a target package, including its Go module identity, source directory,
// and parsed AST files (when available for inline //borrow: directive discovery).
type DependencyInfo struct {
	ImportPath string
	Dir        string
	ModulePath string
	ModuleDir  string
	ModuleMain bool
	Standard   bool
	Files      []*ast.File
	Fset       *token.FileSet
	Info       *types.Info
}

// LoadedPackage holds the parsed ASTs and type-checked information for a single
// Go package.
type LoadedPackage struct {
	ImportPath   string
	Name         string
	Dir          string
	ModulePath   string
	ModuleDir    string
	ModuleMain   bool
	ImportDirs   []string
	Dependencies []DependencyInfo
	Fset         *token.FileSet
	Files        []*ast.File
	Pkg          *types.Package
	Info         *types.Info
}

type goListModule struct {
	Path string `json:"Path"`
	Dir  string `json:"Dir"`
	Main bool   `json:"Main"`
}

// goListPackage models the subset of `go list -json` output needed by loader.
type goListPackage struct {
	Dir        string        `json:"Dir"`
	ImportPath string        `json:"ImportPath"`
	Name       string        `json:"Name"`
	Standard   bool          `json:"Standard"`
	DepOnly    bool          `json:"DepOnly"`
	Export     string        `json:"Export"`
	GoFiles    []string      `json:"GoFiles"`
	Imports    []string      `json:"Imports"`
	Deps       []string      `json:"Deps"`
	Module     *goListModule `json:"Module"`
	Error      *struct {
		Err string `json:"Err"`
	} `json:"Error"`
}

// stdlibCacheKey uniquely identifies a cached standard library package export
// path for a given Go toolchain binary.
type stdlibCacheKey struct {
	goBin      string
	importPath string
}

var (
	stdlibCacheMu    sync.RWMutex
	stdlibExportPath = make(map[stdlibCacheKey]string)
	stdlibDepsCached = make(map[stdlibCacheKey]bool)
)

func cachedStdlibExport(goBin, importPath string) (string, bool) {
	stdlibCacheMu.RLock()
	p, ok := stdlibExportPath[stdlibCacheKey{goBin: goBin, importPath: importPath}]
	stdlibCacheMu.RUnlock()
	return p, ok
}

func isStdlibDepsCached(goBin, importPath string) bool {
	stdlibCacheMu.RLock()
	ok := stdlibDepsCached[stdlibCacheKey{goBin: goBin, importPath: importPath}]
	stdlibCacheMu.RUnlock()
	return ok
}

func isCachedStdlib(goBin, importPath string) bool {
	stdlibCacheMu.RLock()
	key := stdlibCacheKey{goBin: goBin, importPath: importPath}
	_, okExport := stdlibExportPath[key]
	okDeps := stdlibDepsCached[key]
	stdlibCacheMu.RUnlock()
	return okExport || okDeps
}

func cacheStdlibPackages(goBin string, pkgs []*goListPackage, fromDeps bool) {
	stdlibCacheMu.Lock()
	defer stdlibCacheMu.Unlock()
	for _, p := range pkgs {
		if p == nil || !p.Standard || p.Error != nil || p.ImportPath == "" {
			continue
		}
		key := stdlibCacheKey{goBin: goBin, importPath: p.ImportPath}
		if p.Export != "" {
			stdlibExportPath[key] = p.Export
		}
		if fromDeps && (p.Export != "" || p.ImportPath == "unsafe") {
			stdlibDepsCached[key] = true
		}
	}
}

// newTypesInfo initializes a types.Info with all required maps allocated.
func newTypesInfo() *types.Info {
	return &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
}

// LoadPackages resolves the given package patterns (such as "./...",
// "./examples/...", or individual file/directory paths) in dir, parses their
// Go source files, and type-checks them with full support for generics,
// standard library imports, and local workspace packages.
func LoadPackages(dir string, patterns []string) ([]*LoadedPackage, error) {
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("loader: resolve directory %q: %w", dir, err)
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	allMeta, err := runGoListDeps(absDir, true, patterns)
	if err != nil {
		// Fall back to metadata-only listing in case -export failed due to a
		// build error in a target package that conf.Check should report.
		allMeta, err = runGoListDeps(absDir, false, patterns)
		if err != nil {
			return nil, err
		}
	}

	fset := token.NewFileSet()
	imp := newWorkspaceImporter(fset, absDir, false)

	// Separate target packages from dependency-only packages, register
	// workspace package metadata, and populate pre-compiled export paths from
	// the single `go list -deps -json -export` invocation.
	var targetMeta []*goListPackage
	var workspaceMeta []*goListPackage
	for _, meta := range allMeta {
		if !meta.DepOnly {
			targetMeta = append(targetMeta, meta)
		}
		if !meta.DepOnly || (meta.Module != nil && meta.Module.Main) || (meta.Module == nil && !meta.Standard) {
			workspaceMeta = append(workspaceMeta, meta)
		}
	}
	imp.registerAllMetadata(allMeta)
	imp.registerMetadata(workspaceMeta)
	imp.registerExports(allMeta, true)

	loaded := make([]*LoadedPackage, 0, len(targetMeta))
	for _, meta := range targetMeta {
		if meta.Error != nil && meta.Error.Err != "" {
			return nil, fmt.Errorf("loader: package %q: %s", meta.ImportPath, meta.Error.Err)
		}
		if len(meta.GoFiles) == 0 {
			continue
		}
		lp, err := imp.loadFromMeta(meta)
		if err != nil {
			return nil, err
		}
		lp.Dependencies, lp.ImportDirs = imp.collectDependencies(lp, meta, nil)
		loaded = append(loaded, lp)
	}
	return loaded, nil
}

// LoadPackageTypes directly loads full *types.Package instances (with complete
// package scopes, never partial transitive gc export stubs) for the requested
// Go package import paths resolved relative to dir.
func LoadPackageTypes(dir string, importPaths []string) (map[string]*types.Package, error) {
	if len(importPaths) == 0 {
		return map[string]*types.Package{}, nil
	}
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("loader: resolve directory %q: %w", dir, err)
	}

	seen := make(map[string]struct{}, len(importPaths))
	uniq := make([]string, 0, len(importPaths))
	for _, p := range importPaths {
		if p == "" || p == "unsafe" || p == "C" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		uniq = append(uniq, p)
	}
	sort.Strings(uniq)
	if len(uniq) == 0 {
		return map[string]*types.Package{}, nil
	}

	allMeta, err := runGoListDeps(absDir, true, uniq)
	if err != nil {
		allMeta, err = runGoListDeps(absDir, false, uniq)
		if err != nil {
			// If any single import path is invalid/unresolvable (e.g. a typo in a
			// user schema checked by -check-schema), load each valid path
			// individually so callers can report only the unresolved package(s).
			if len(uniq) == 1 {
				return map[string]*types.Package{}, nil
			}
			out := make(map[string]*types.Package, len(uniq))
			for _, p := range uniq {
				sub, subErr := LoadPackageTypes(absDir, []string{p})
				if subErr == nil {
					for k, v := range sub {
						out[k] = v
					}
				}
			}
			return out, nil
		}
	}

	fset := token.NewFileSet()
	imp := newWorkspaceImporter(fset, absDir, false)
	var workspaceMeta []*goListPackage
	for _, meta := range allMeta {
		if (meta.Module != nil && meta.Module.Main) || (meta.Module == nil && !meta.Standard) {
			workspaceMeta = append(workspaceMeta, meta)
		}
	}
	imp.registerAllMetadata(allMeta)
	imp.registerMetadata(workspaceMeta)
	imp.registerExports(allMeta, true)

	out := make(map[string]*types.Package, len(uniq))
	for _, p := range uniq {
		// Workspace packages are type-checked from source and always have complete scopes.
		imp.mu.Lock()
		meta, isWorkspace := imp.metaByPath[p]
		imp.mu.Unlock()
		if isWorkspace && meta != nil && len(meta.GoFiles) > 0 {
			lp, loadErr := imp.loadFromMeta(meta)
			if loadErr == nil && lp != nil && lp.Pkg != nil {
				out[p] = lp.Pkg
				continue
			}
		}

		// For compiled packages (stdlib and external dependencies), use a fresh
		// gc export-data importer per requested package so an earlier package's
		// transitive export stub cannot shadow p's own full export scope.
		freshGC := importer.ForCompiler(fset, "gc", imp.lookupExport)
		if tp, impErr := freshGC.Import(p); impErr == nil && tp != nil {
			out[p] = tp
		}
	}
	return out, nil
}

// LoadSource parses and type-checks a single in-memory Go source file with
// access to both the Go standard library and any local workspace packages
// reachable from workspaceDir.
func LoadSource(fset *token.FileSet, pkgName, filename, src string, workspaceDir string) (*LoadedPackage, error) {
	if fset == nil {
		fset = token.NewFileSet()
	}
	if filename == "" {
		filename = "source.go"
	}
	if workspaceDir == "" {
		workspaceDir = "."
	}
	absDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("loader: resolve workspace directory %q: %w", workspaceDir, err)
	}

	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("loader: parse %q: %w", filename, err)
	}

	if pkgName == "" {
		pkgName = file.Name.Name
	}

	directImports := collectFileImports(file)
	imp := newWorkspaceImporter(fset, absDir, false)
	if len(directImports) > 0 {
		imp.preloadExportsForImports(absDir, directImports)
	}

	info := newTypesInfo()
	conf := types.Config{
		Importer: imp,
	}

	pkg, err := conf.Check(pkgName, fset, []*ast.File{file}, info)
	if err != nil {
		return nil, fmt.Errorf("loader: type-check %q: %w", pkgName, err)
	}

	lp := &LoadedPackage{
		ImportPath: pkgName,
		Name:       pkg.Name(),
		Dir:        absDir,
		Fset:       fset,
		Files:      []*ast.File{file},
		Pkg:        pkg,
		Info:       info,
	}
	if modPath, modDir := findModuleFromGoMod(absDir); modPath != "" && (pkgName == modPath || strings.HasPrefix(pkgName, modPath+"/")) {
		lp.ModulePath = modPath
		lp.ModuleDir = modDir
		lp.ModuleMain = true
	}
	lp.Dependencies, lp.ImportDirs = imp.collectDependencies(lp, nil, directImports)
	return lp, nil
}

func collectFileImports(file *ast.File) []string {
	if file == nil || len(file.Imports) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(file.Imports))
	imports := make([]string, 0, len(file.Imports))
	for _, spec := range file.Imports {
		if spec.Path == nil {
			continue
		}
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil || p == "" || p == "unsafe" || p == "C" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		imports = append(imports, p)
	}
	return imports
}

// workspaceImporter implements types.Importer and types.ImporterFrom.
// It resolves local workspace packages by parsing and type-checking them from
// source using a shared token.FileSet, and delegates standard library (and
// external) packages to the default compiler importer with an on-demand
// `go list -export` fallback.
type workspaceImporter struct {
	fset         *token.FileSet
	workspaceDir string
	goBin        string
	gcImp        types.Importer

	mu            sync.Mutex
	metaByPath    map[string]*goListPackage
	allMetaByPath map[string]*goListPackage
	loaded        map[string]*LoadedPackage
	depFiles      map[string][]*ast.File
	pkgs          map[string]*types.Package
	inProgress    map[string]bool
	exportPath    map[string]string
}

func newWorkspaceImporter(fset *token.FileSet, workspaceDir string, preloadWorkspace bool) *workspaceImporter {
	imp := &workspaceImporter{
		fset:          fset,
		workspaceDir:  workspaceDir,
		goBin:         goBinary(),
		metaByPath:    make(map[string]*goListPackage),
		allMetaByPath: make(map[string]*goListPackage),
		loaded:        make(map[string]*LoadedPackage),
		depFiles:      make(map[string][]*ast.File),
		pkgs:          make(map[string]*types.Package),
		inProgress:    make(map[string]bool),
		exportPath:    make(map[string]string),
	}
	imp.gcImp = importer.ForCompiler(fset, "gc", imp.lookupExport)

	// Best-effort preload of workspace packages from the module root so local
	// imports resolve immediately from source without repeated `go list` calls.
	if preloadWorkspace {
		rootDir := findModuleRoot(workspaceDir)
		if rootDir != "" {
			if pkgs, err := runGoList(rootDir, false, []string{"./..."}); err == nil {
				imp.registerAllMetadata(pkgs)
				imp.registerMetadata(pkgs)
			}
		}
	}

	return imp
}

func (w *workspaceImporter) collectDependencies(lp *LoadedPackage, meta *goListPackage, directImports []string) ([]DependencyInfo, []string) {
	queue := make([]string, 0, len(directImports)+8)
	if meta != nil {
		queue = append(queue, meta.Imports...)
		queue = append(queue, meta.Deps...)
	}
	queue = append(queue, directImports...)
	if lp != nil && lp.Pkg != nil {
		for _, imp := range lp.Pkg.Imports() {
			if imp != nil {
				queue = append(queue, imp.Path())
			}
		}
	}

	selfPath := ""
	selfDir := ""
	if lp != nil {
		selfPath = lp.ImportPath
		selfDir = filepath.Clean(lp.Dir)
	}

	type depSnapshot struct {
		path   string
		meta   *goListPackage
		loaded *LoadedPackage
	}

	seen := make(map[string]struct{}, len(queue))
	var depPaths []string

	w.mu.Lock()
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p == "" || p == "unsafe" || p == "C" || p == selfPath {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		depPaths = append(depPaths, p)

		if m := w.allMetaByPath[p]; m != nil {
			queue = append(queue, m.Imports...)
			queue = append(queue, m.Deps...)
		}
		if depLP := w.loaded[p]; depLP != nil && depLP.Pkg != nil {
			for _, imp := range depLP.Pkg.Imports() {
				if imp != nil {
					queue = append(queue, imp.Path())
				}
			}
		}
		if tpkg := w.pkgs[p]; tpkg != nil {
			for _, imp := range tpkg.Imports() {
				if imp != nil {
					queue = append(queue, imp.Path())
				}
			}
		}
	}
	sort.Strings(depPaths)

	snaps := make([]depSnapshot, 0, len(depPaths))
	for _, p := range depPaths {
		snaps = append(snaps, depSnapshot{
			path:   p,
			meta:   w.allMetaByPath[p],
			loaded: w.loaded[p],
		})
	}
	w.mu.Unlock()

	deps := make([]DependencyInfo, 0, len(snaps))
	seenDirs := make(map[string]struct{})
	if selfDir != "" && selfDir != "." {
		seenDirs[selfDir] = struct{}{}
	} else if lp != nil && lp.Dir != "" {
		seenDirs[filepath.Clean(lp.Dir)] = struct{}{}
	}
	var importDirs []string

	for _, snap := range snaps {
		di := DependencyInfo{ImportPath: snap.path}
		if snap.meta != nil {
			di.Dir = snap.meta.Dir
			di.Standard = snap.meta.Standard
			if snap.meta.Module != nil {
				di.ModulePath = snap.meta.Module.Path
				di.ModuleDir = snap.meta.Module.Dir
				di.ModuleMain = snap.meta.Module.Main
			}
		}
		if snap.loaded != nil {
			if di.Dir == "" {
				di.Dir = snap.loaded.Dir
			}
			if di.ModulePath == "" && snap.loaded.ModulePath != "" {
				di.ModulePath = snap.loaded.ModulePath
				di.ModuleDir = snap.loaded.ModuleDir
				di.ModuleMain = snap.loaded.ModuleMain
			}
			di.Files = snap.loaded.Files
			di.Fset = snap.loaded.Fset
			di.Info = snap.loaded.Info
		} else if !di.Standard && snap.meta != nil && snap.meta.Dir != "" && len(snap.meta.GoFiles) > 0 {
			di.Files = w.parseDirectiveFiles(snap.meta)
			if filesHaveGenericFuncs(di.Files) {
				if depLP, err := w.loadFromMeta(snap.meta); err == nil && depLP != nil {
					di.Files = depLP.Files
					di.Fset = depLP.Fset
					di.Info = depLP.Info
				}
			}
		}
		if !di.Standard && di.ModulePath == "" && isCachedStdlib(w.goBin, snap.path) {
			di.Standard = true
		}

		deps = append(deps, di)

		if !di.Standard && di.Dir != "" {
			clean := filepath.Clean(di.Dir)
			if _, ok := seenDirs[clean]; !ok {
				seenDirs[clean] = struct{}{}
				importDirs = append(importDirs, di.Dir)
			}
		}
	}

	return deps, importDirs
}

func filesHaveGenericFuncs(files []*ast.File) bool {
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if fd.Type != nil && fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0 {
				return true
			}
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				rt := fd.Recv.List[0].Type
				if star, ok := rt.(*ast.StarExpr); ok {
					rt = star.X
				}
				switch rt.(type) {
				case *ast.IndexExpr, *ast.IndexListExpr:
					return true
				}
			}
		}
	}
	return false
}

func (w *workspaceImporter) parseDirectiveFiles(meta *goListPackage) []*ast.File {
	if meta == nil || meta.Standard || meta.Dir == "" || len(meta.GoFiles) == 0 {
		return nil
	}
	w.mu.Lock()
	if cached, ok := w.depFiles[meta.ImportPath]; ok {
		w.mu.Unlock()
		return cached
	}
	w.mu.Unlock()

	var files []*ast.File
	for _, name := range meta.GoFiles {
		fullPath := filepath.Join(meta.Dir, name)
		data, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		if !bytes.Contains(data, []byte("borrow:")) {
			continue
		}
		f, err := parser.ParseFile(w.fset, fullPath, data, parser.ParseComments)
		if err != nil {
			continue
		}
		files = append(files, f)
	}

	w.mu.Lock()
	w.depFiles[meta.ImportPath] = files
	w.mu.Unlock()
	return files
}

func (w *workspaceImporter) registerExports(pkgs []*goListPackage, fromDeps bool) {
	w.mu.Lock()
	for _, p := range pkgs {
		if p == nil || p.ImportPath == "" || p.Error != nil {
			continue
		}
		if p.Export != "" {
			w.exportPath[p.ImportPath] = p.Export
		}
	}
	w.mu.Unlock()
	cacheStdlibPackages(w.goBin, pkgs, fromDeps)
}

// preloadExportsForImports resolves export paths for all non-workspace imports
// (including imports of local workspace packages in metaByPath) in a single
// `go list -deps -json -export` invocation.
func (w *workspaceImporter) preloadExportsForImports(dir string, importPaths []string) {
	queue := append([]string(nil), importPaths...)
	seen := make(map[string]struct{}, len(queue))
	var toResolve []string

	w.mu.Lock()
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p == "" || p == "unsafe" || p == "C" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}

		if meta, isWorkspace := w.metaByPath[p]; isWorkspace {
			queue = append(queue, meta.Imports...)
			continue
		}
		if isStdlibDepsCached(w.goBin, p) {
			continue
		}
		toResolve = append(toResolve, p)
	}
	w.mu.Unlock()

	if len(toResolve) == 0 {
		return
	}
	pkgs, err := runGoListDeps(dir, true, toResolve)
	if err != nil {
		pkgs, err = runGoListDeps(dir, false, toResolve)
		if err != nil {
			return
		}
	}
	var workspaceMeta []*goListPackage
	for _, p := range pkgs {
		if p != nil && ((p.Module != nil && p.Module.Main) || (p.Module == nil && !p.Standard)) {
			workspaceMeta = append(workspaceMeta, p)
		}
	}
	w.registerAllMetadata(pkgs)
	w.registerMetadata(workspaceMeta)
	w.registerExports(pkgs, true)
}

func (w *workspaceImporter) registerAllMetadata(pkgs []*goListPackage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range pkgs {
		if p == nil || p.ImportPath == "" || p.Error != nil {
			continue
		}
		if existing, exists := w.allMetaByPath[p.ImportPath]; !exists || (existing.Module == nil && p.Module != nil) || (existing.Dir == "" && p.Dir != "") {
			w.allMetaByPath[p.ImportPath] = p
		}
	}
}

func (w *workspaceImporter) registerMetadata(pkgs []*goListPackage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range pkgs {
		if p == nil || p.ImportPath == "" || p.Error != nil {
			continue
		}
		if _, exists := w.metaByPath[p.ImportPath]; !exists {
			w.metaByPath[p.ImportPath] = p
		}
	}
}

// Import implements types.Importer.
func (w *workspaceImporter) Import(path string) (*types.Package, error) {
	return w.ImportFrom(path, w.workspaceDir, 0)
}

// ImportFrom implements types.ImporterFrom.
func (w *workspaceImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}

	w.mu.Lock()
	if pkg, ok := w.pkgs[path]; ok {
		w.mu.Unlock()
		return pkg, nil
	}
	meta, isWorkspace := w.metaByPath[path]
	depMeta := w.allMetaByPath[path]
	w.mu.Unlock()

	// Prefer type-checking local workspace packages directly from source so
	// unbuilt local changes are picked up and share the same FileSet.
	if isWorkspace && !meta.Standard && len(meta.GoFiles) > 0 {
		lp, err := w.loadFromMeta(meta)
		if err != nil {
			return nil, err
		}
		return lp.Pkg, nil
	}

	// If metadata for a non-standard dependency was already collected by
	// `go list -deps`, try loading it from source without spawning another
	// `go list` subprocess; fall back to export data on failure (e.g. cgo).
	if depMeta != nil && depMeta.Error == nil && !depMeta.Standard && len(depMeta.GoFiles) > 0 {
		if lp, loadErr := w.loadFromMeta(depMeta); loadErr == nil {
			return lp.Pkg, nil
		}
	}

	// Fall back to resolving local non-stdlib packages via `go list -json`.
	searchDir := dir
	if searchDir == "" {
		searchDir = w.workspaceDir
	}
	if depMeta == nil && strings.Contains(path, ".") {
		resolved, err := runGoList(searchDir, false, []string{path})
		if err == nil && len(resolved) > 0 {
			m := resolved[0]
			if m.Error == nil && !m.Standard && len(m.GoFiles) > 0 {
				w.registerAllMetadata(resolved)
				w.registerMetadata(resolved)
				lp, loadErr := w.loadFromMeta(m)
				if loadErr == nil {
					return lp.Pkg, nil
				}
			}
		}
	}

	// Import via the shared gc export-data importer so all transitive stdlib
	// and external packages share identical *types.Package instances.
	pkg, expErr := w.importFromExport(path, searchDir)
	if expErr != nil {
		return nil, fmt.Errorf("loader: import %q: %w", path, expErr)
	}
	w.mu.Lock()
	w.pkgs[path] = pkg
	w.mu.Unlock()
	return pkg, nil
}

// lookupExport resolves compiled export data for a package path, checking
// pre-populated and process-cached paths before falling back to `go list -export -json`.
func (w *workspaceImporter) lookupExport(p string) (io.ReadCloser, error) {
	w.mu.Lock()
	expFile := w.exportPath[p]
	w.mu.Unlock()
	if expFile == "" {
		if cached, ok := cachedStdlibExport(w.goBin, p); ok {
			expFile = cached
		}
	}
	if expFile != "" {
		if _, err := os.Stat(expFile); err == nil {
			return os.Open(expFile)
		}
	}
	sub, subErr := runGoList(w.workspaceDir, true, []string{p})
	if subErr != nil || len(sub) == 0 || sub[0].Export == "" {
		return nil, fmt.Errorf("no export file for %q", p)
	}
	w.registerAllMetadata(sub)
	w.registerExports(sub, false)
	return os.Open(sub[0].Export)
}

// importFromExport obtains compiled export data for path (using cached or
// pre-populated paths when available, or a single `go list -deps -export -json`
// invocation on miss) and imports it via the shared go/importer compiler importer.
func (w *workspaceImporter) importFromExport(path, dir string) (*types.Package, error) {
	w.mu.Lock()
	_, cached := w.exportPath[path]
	w.mu.Unlock()
	if !cached {
		if exp, ok := cachedStdlibExport(w.goBin, path); ok {
			w.mu.Lock()
			w.exportPath[path] = exp
			w.mu.Unlock()
			cached = true
		}
	}
	if !cached {
		pkgs, err := runGoListDeps(dir, true, []string{path})
		if err != nil {
			return nil, err
		}
		w.registerAllMetadata(pkgs)
		w.registerExports(pkgs, true)
		var m *goListPackage
		for _, cand := range pkgs {
			if cand.ImportPath == path {
				m = cand
				break
			}
		}
		if m == nil {
			return nil, fmt.Errorf("package %q not found", path)
		}
		if m.Error != nil && m.Error.Err != "" {
			return nil, fmt.Errorf("%s", m.Error.Err)
		}
		if m.Export == "" {
			return nil, fmt.Errorf("no export data available for %q", path)
		}
	}
	return w.gcImp.Import(path)
}

// loadFromMeta parses and type-checks a package from its GoFiles metadata,
// caching the resulting LoadedPackage and *types.Package.
func (w *workspaceImporter) loadFromMeta(meta *goListPackage) (*LoadedPackage, error) {
	w.mu.Lock()
	if lp, ok := w.loaded[meta.ImportPath]; ok {
		w.mu.Unlock()
		return lp, nil
	}
	if w.inProgress[meta.ImportPath] {
		w.mu.Unlock()
		return nil, fmt.Errorf("loader: import cycle detected involving %q", meta.ImportPath)
	}
	w.inProgress[meta.ImportPath] = true
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		delete(w.inProgress, meta.ImportPath)
		w.mu.Unlock()
	}()

	files := make([]*ast.File, 0, len(meta.GoFiles))
	for _, name := range meta.GoFiles {
		fullPath := filepath.Join(meta.Dir, name)
		f, err := parser.ParseFile(w.fset, fullPath, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("loader: parse %q: %w", fullPath, err)
		}
		files = append(files, f)
	}

	info := newTypesInfo()
	conf := types.Config{
		Importer: w,
	}

	pkg, err := conf.Check(meta.ImportPath, w.fset, files, info)
	if err != nil {
		return nil, fmt.Errorf("loader: type-check %q: %w", meta.ImportPath, err)
	}

	var modPath, modDir string
	var modMain bool
	if meta.Module != nil {
		modPath = meta.Module.Path
		modDir = meta.Module.Dir
		modMain = meta.Module.Main
	}
	lp := &LoadedPackage{
		ImportPath: meta.ImportPath,
		Name:       pkg.Name(),
		Dir:        meta.Dir,
		ModulePath: modPath,
		ModuleDir:  modDir,
		ModuleMain: modMain,
		Fset:       w.fset,
		Files:      files,
		Pkg:        pkg,
		Info:       info,
	}

	w.mu.Lock()
	w.loaded[meta.ImportPath] = lp
	w.pkgs[meta.ImportPath] = pkg
	w.mu.Unlock()

	return lp, nil
}

var (
	resolvedGoBinMu    sync.Mutex
	resolvedGoBinCache = make(map[string]string)
)

// goBinary returns the path to the go tool, honoring GO_BORROW_GO_BIN when set
// (used by hermetic Bazel test targets to point at the Bazel-managed Go SDK).
func goBinary() string {
	p := os.Getenv("GO_BORROW_GO_BIN")
	if p == "" {
		return "go"
	}

	resolvedGoBinMu.Lock()
	if cached, ok := resolvedGoBinCache[p]; ok {
		resolvedGoBinMu.Unlock()
		return cached
	}
	resolvedGoBinMu.Unlock()

	resolved := p
	if !filepath.IsAbs(resolved) {
		if srcdir := os.Getenv("TEST_SRCDIR"); srcdir != "" {
			cand := filepath.Clean(filepath.Join(srcdir, "_main", resolved))
			if _, err := os.Stat(cand); err == nil {
				resolved = cand
			}
		}
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}

	// If GO_BORROW_GO_BIN points to a runner wrapper (such as Bazel's
	// @rules_go//go binary, which expects a go.mod in cwd), resolve the
	// underlying GOROOT/bin/go executable once so invocations from child
	// directories without a local go.mod work cleanly.
	cmd := exec.Command(resolved, "env", "GOROOT")
	if srcdir := os.Getenv("TEST_SRCDIR"); srcdir != "" {
		mainDir := filepath.Join(srcdir, "_main")
		if info, err := os.Stat(mainDir); err == nil && info.IsDir() {
			cmd.Dir = mainDir
		}
	}
	if out, err := cmd.Output(); err == nil {
		goroot := strings.TrimSpace(string(out))
		if goroot != "" {
			realGo := filepath.Join(goroot, "bin", "go")
			if runtime.GOOS == "windows" {
				realGo += ".exe"
			}
			if info, err := os.Stat(realGo); err == nil && !info.IsDir() {
				resolved = realGo
			}
		}
	}

	resolvedGoBinMu.Lock()
	resolvedGoBinCache[p] = resolved
	resolvedGoBinMu.Unlock()
	return resolved
}

// runGoList executes `go list -json` (optionally with `-export`) in dir for
// the given patterns and decodes the concatenated JSON stream.
func runGoList(dir string, export bool, patterns []string) ([]*goListPackage, error) {
	return runGoListWithFlags(dir, false, export, patterns)
}

// runGoListDeps executes `go list -deps -json` (optionally with `-export`) in
// dir for the given patterns and decodes the concatenated JSON stream.
func runGoListDeps(dir string, export bool, patterns []string) ([]*goListPackage, error) {
	return runGoListWithFlags(dir, true, export, patterns)
}

func runGoListWithFlags(dir string, deps, export bool, patterns []string) ([]*goListPackage, error) {
	args := []string{"list"}
	if deps {
		args = append(args, "-deps")
	}
	args = append(args, "-json")
	if export {
		args = append(args, "-export")
	}
	args = append(args, "--")
	args = append(args, patterns...)

	cmd := exec.Command(goBinary(), args...)
	cmd.Dir = dir

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("loader: go %s: %w: %s", strings.Join(args, " "), err, errMsg)
		}
		return nil, fmt.Errorf("loader: go %s: %w", strings.Join(args, " "), err)
	}

	var pkgs []*goListPackage
	dec := json.NewDecoder(&stdout)
	for {
		var p goListPackage
		if err := dec.Decode(&p); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("loader: decode go list output: %w", err)
		}
		pkgs = append(pkgs, &p)
	}
	return pkgs, nil
}

// findModuleRoot returns the module root directory for dir, or "" if dir is
// not inside a Go module.
func findModuleRoot(dir string) string {
	cmd := exec.Command(goBinary(), "list", "-m", "-f", "{{.Dir}}")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	root := strings.TrimSpace(string(out))
	// In multi-module workspaces `go list -m` may return multiple lines; take
	// the first line that is an ancestor of dir, or fall back to the first line.
	lines := strings.Split(root, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && strings.HasPrefix(dir, line) {
			return line
		}
	}
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0])
	}
	return ""
}

// findModuleFromGoMod walks upward from dir to find the nearest go.mod file
// and returns its declared module path and directory without spawning a
// subprocess.
func findModuleFromGoMod(dir string) (string, string) {
	if dir == "" {
		return "", ""
	}
	cur := filepath.Clean(dir)
	for {
		modFile := filepath.Join(cur, "go.mod")
		if data, err := os.ReadFile(modFile); err == nil {
			for _, rawLine := range strings.Split(string(data), "\n") {
				line := strings.TrimSpace(rawLine)
				if idx := strings.Index(line, "//"); idx >= 0 {
					line = strings.TrimSpace(line[:idx])
				}
				if strings.HasPrefix(line, "module ") || strings.HasPrefix(line, "module\t") {
					rest := strings.TrimSpace(line[len("module"):])
					if unq, err := strconv.Unquote(rest); err == nil {
						return unq, cur
					}
					fields := strings.Fields(rest)
					if len(fields) > 0 {
						return fields[0], cur
					}
				}
			}
			return "", cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", ""
		}
		cur = parent
	}
}
