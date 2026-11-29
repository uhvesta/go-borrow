// Package schema defines retroactive ownership and borrowing specifications
// for Go standard library and third-party packages.
//
// Users can author .borrow.toml or .borrow.yaml/.borrow.yml files to describe
// ownership modes, borrow lifetimes, and resource drop requirements for
// external packages without modifying their source code.
package schema

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

//go:embed stdlib.borrow.toml
var stdlibSchemaTOML []byte

// Mode describes the ownership or borrowing semantics of a type, parameter,
// receiver, or return value.
type Mode string

const (
	// ModeCopy indicates a value is freely copyable with no move or borrow restriction.
	ModeCopy Mode = "copy"
	// ModeOwned indicates a move-only owned resource.
	ModeOwned Mode = "owned"
	// ModeRef indicates a shared immutable borrow.
	ModeRef Mode = "ref"
	// ModeMut indicates an exclusive mutable borrow.
	ModeMut Mode = "mut"
	// ModeMove indicates the operation consumes and invalidates the argument or receiver.
	ModeMove Mode = "move"
	// ModeShared indicates a thread-safe shared handle copyable across goroutines.
	ModeShared Mode = "shared"
)

// IsValid reports whether m is a recognized ownership mode.
func (m Mode) IsValid() bool {
	switch m {
	case ModeCopy, ModeOwned, ModeRef, ModeMut, ModeMove, ModeShared:
		return true
	default:
		return false
	}
}

// TypeSpec describes ownership semantics for a named type.
type TypeSpec struct {
	Mode        Mode
	MustDrop    bool
	DropMethods []string
	Doc         string
}

// ParamSpec describes ownership and borrowing semantics for a function or
// method parameter. In TOML it may be represented either as a shorthand mode
// string (e.g. "ref") or as an inline table with additional fields.
type ParamSpec struct {
	Mode     Mode
	Lifetime string
	Escapes  bool
	Variadic bool
}

// ReturnSpec describes ownership and borrowing semantics for a function or
// method return value. In TOML it may be represented either as a shorthand
// mode string (e.g. "owned") or as an inline table specifying borrows_from.
type ReturnSpec struct {
	Mode        Mode
	BorrowsFrom string
}

// FuncSpec describes ownership and borrowing semantics for a package function
// or a method on a type.
type FuncSpec struct {
	Receiver Mode
	Params   []ParamSpec
	Returns  []ReturnSpec
	Doc      string
}

// PackageSpec holds ownership specifications for all annotated symbols in a
// single Go package.
type PackageSpec struct {
	Types     map[string]TypeSpec
	Functions map[string]FuncSpec
	Methods   map[string]FuncSpec
}

// File represents a top-level .borrow.toml or .borrow.yaml schema document.
type File struct {
	Version  string
	Includes []string
	Policies []PolicyRule
	Packages map[string]PackageSpec
}

// LoadOptions controls origin-based restrictions when loading schema documents
// into a Registry. The zero value imposes no restrictions (appropriate for
// built-in stdlib schemas, consumer workspace schemas, and explicit -schema
// files).
type LoadOptions struct {
	// AllowedModule, if non-empty, restricts package annotations in the loaded
	// schema (and any files it includes) to packages belonging to this Go
	// module.
	AllowedModule string

	// AllowedModuleDir, if non-empty, is the filesystem root directory of
	// AllowedModule (from `go list`). When present, it is used to detect nested
	// Go modules (subdirectories containing their own go.mod) even for packages
	// not imported in the current build graph.
	AllowedModuleDir string

	// AllowedPackage, if non-empty and AllowedModule is empty, restricts
	// package annotations to this exact Go package import path.
	AllowedPackage string

	// PackageModule, if non-nil, resolves the owning Go module path for a
	// package import path (typically from `go list` metadata). When it returns
	// (mod, true), pkgPath belongs to AllowedModule iff mod == AllowedModule.
	PackageModule func(pkgPath string) (string, bool)

	// OtherModules lists other known Go module paths in the build graph. If a
	// package import path falls under a more specific module in OtherModules
	// than AllowedModule, it is rejected as belonging to a separate nested
	// module.
	OtherModules []string

	// SkipOutOfModule, when true alongside AllowedModule or AllowedPackage,
	// silently skips package sections outside the allowed scope instead of
	// returning an error. Used when extracting in-module producer contracts
	// from a directory that also hosts consumer workspace files.
	SkipOutOfModule bool

	// IgnorePolicies, when true, ignores any [[policies]] rules declared in the
	// loaded schema and any files it includes.
	IgnorePolicies bool

	// ForbidOverrideLocked, when true, rejects any schema entry (including via
	// transitive `includes`) that attempts to redefine a symbol previously
	// locked via Registry.LockExisting (e.g., producer-defined contracts).
	ForbidOverrideLocked bool

	// Source optionally labels the origin of bytes loaded via Load*BytesWithOptions
	// (e.g. "stdlib.borrow.toml") for provenance in conflict errors.
	Source string
}

// Registry stores merged ownership specifications and path policies across
// packages. Later loads override earlier ones on a per-symbol / per-path basis
// unless symbols have been locked via LockExisting.
type Registry struct {
	packages     map[string]*PackageSpec
	policies     []PolicyRule
	origins      map[string]string
	locked       map[string]string
	userPackages map[string]bool // packages declared outside embedded stdlib
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		packages:     make(map[string]*PackageSpec),
		origins:      make(map[string]string),
		locked:       make(map[string]string),
		userPackages: make(map[string]bool),
	}
}

// SetSymbolOrigin records a human-readable declaration location (such as
// "inline //borrow: at path/file.go:12") for a registered symbol.
func (r *Registry) SetSymbolOrigin(kind, pkgPath, name, origin string) {
	if r == nil || origin == "" {
		return
	}
	if r.origins == nil {
		r.origins = make(map[string]string)
	}
	r.origins[lockedSymbolKey(kind, pkgPath, name)] = origin
}

// LockExisting marks all symbols currently registered in r as producer-defined
// so subsequent loads with LoadOptions.ForbidOverrideLocked cannot override
// them (while still allowing new annotations for unannotated symbols or
// packages).
func (r *Registry) LockExisting() {
	if r == nil {
		return
	}
	if r.locked == nil {
		r.locked = make(map[string]string)
	}
	lockKey := func(kind, pkgPath, name string) {
		k := lockedSymbolKey(kind, pkgPath, name)
		orig := r.origins[k]
		if orig == "" {
			orig = "producer schema"
		}
		r.locked[k] = orig
	}
	for pkgPath, pkg := range r.packages {
		for name := range pkg.Types {
			lockKey("type", pkgPath, name)
		}
		for name := range pkg.Functions {
			lockKey("func", pkgPath, name)
		}
		for name := range pkg.Methods {
			lockKey("method", pkgPath, name)
		}
	}
}

// IsMethodLocked reports whether the given method was defined by a producer
// (locked via LockExisting) and returns its declared origin if locked.
func (r *Registry) IsMethodLocked(pkgPath, typeName string, isPtr bool, methodName string) (string, bool) {
	if r == nil || len(r.locked) == 0 {
		return "", false
	}
	key := fmt.Sprintf("(%s).%s", typeName, methodName)
	if isPtr {
		key = fmt.Sprintf("(*%s).%s", typeName, methodName)
	}
	orig, ok := r.locked[lockedSymbolKey("method", pkgPath, key)]
	return orig, ok
}

func lockedSymbolKey(kind, pkgPath, name string) string {
	if kind == "method" {
		name = canonicalMethodName(name)
	}
	return kind + ":" + pkgPath + ":" + name
}

func canonicalMethodName(name string) string {
	if !strings.HasPrefix(name, "(") {
		return name
	}
	closeIdx := strings.Index(name, ").")
	if closeIdx <= 1 || closeIdx+2 >= len(name) {
		return name
	}
	recv := strings.TrimPrefix(name[1:closeIdx], "*")
	method := name[closeIdx+2:]
	if recv == "" || method == "" {
		return name
	}
	return recv + "." + method
}

func alternateMethodSpelling(name string) (string, bool) {
	if !strings.HasPrefix(name, "(") {
		return "", false
	}
	closeIdx := strings.Index(name, ").")
	if closeIdx <= 1 || closeIdx+2 >= len(name) {
		return "", false
	}
	recv := name[1:closeIdx]
	method := name[closeIdx+2:]
	if recv == "" || method == "" {
		return "", false
	}
	if strings.HasPrefix(recv, "*") {
		return "(" + strings.TrimPrefix(recv, "*") + ")." + method, true
	}
	return "(*" + recv + ")." + method, true
}

const embeddedStdlibSource = "<embedded>:stdlib.borrow.toml"

func sameSchemaSource(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.HasPrefix(a, "<embedded>:") || strings.HasPrefix(b, "<embedded>:") ||
		strings.HasPrefix(a, "inline //borrow:") || strings.HasPrefix(b, "inline //borrow:") {
		return false
	}
	if a == b {
		return true
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil && errB == nil {
		if realA, err := filepath.EvalSymlinks(absA); err == nil {
			absA = realA
		}
		if realB, err := filepath.EvalSymlinks(absB); err == nil {
			absB = realB
		}
		return filepath.Clean(absA) == filepath.Clean(absB)
	}
	return false
}

// DefaultRegistry returns a Registry preloaded with the embedded Go standard
// library ownership specifications.
func DefaultRegistry() (*Registry, error) {
	reg := NewRegistry()
	if err := reg.LoadTOMLBytesWithOptions(stdlibSchemaTOML, LoadOptions{Source: embeddedStdlibSource}); err != nil {
		return nil, fmt.Errorf("loading embedded stdlib schema: %w", err)
	}
	return reg, nil
}

// LoadTOMLBytes parses, validates, and merges a TOML schema document into r.
// Symbols defined in data override previously registered specs for the same
// package and symbol name.
func (r *Registry) LoadTOMLBytes(data []byte) error {
	return r.LoadTOMLBytesWithOptions(data, LoadOptions{})
}

// LoadTOMLBytesWithOptions parses, validates, enforces opts, and merges a TOML
// schema document into r.
func (r *Registry) LoadTOMLBytesWithOptions(data []byte, opts LoadOptions) error {
	raw, err := parseTOML(data)
	if err != nil {
		return fmt.Errorf("parsing schema TOML: %w", err)
	}
	return r.decodeAndMerge(raw, "TOML", opts)
}

// LoadYAMLBytes parses, validates, and merges a YAML schema document into r.
// Symbols defined in data override previously registered specs for the same
// package and symbol name.
func (r *Registry) LoadYAMLBytes(data []byte) error {
	return r.LoadYAMLBytesWithOptions(data, LoadOptions{})
}

// LoadYAMLBytesWithOptions parses, validates, enforces opts, and merges a YAML
// schema document into r.
func (r *Registry) LoadYAMLBytesWithOptions(data []byte, opts LoadOptions) error {
	raw, err := parseYAML(data)
	if err != nil {
		return fmt.Errorf("parsing schema YAML: %w", err)
	}
	return r.decodeAndMerge(raw, "YAML", opts)
}

// LoadBytes parses, validates, and merges a schema document (TOML or YAML)
// into r, auto-detecting the format from the content and defaulting to TOML.
func (r *Registry) LoadBytes(data []byte) error {
	return r.LoadBytesWithOptions(data, LoadOptions{})
}

// LoadBytesWithOptions parses, validates, enforces opts, and merges a schema
// document (TOML or YAML) into r.
func (r *Registry) LoadBytesWithOptions(data []byte, opts LoadOptions) error {
	if looksLikeYAML(data) {
		return r.LoadYAMLBytesWithOptions(data, opts)
	}
	return r.LoadTOMLBytesWithOptions(data, opts)
}

func looksLikeYAML(data []byte) bool {
	s := strings.TrimPrefix(string(data), "\uFEFF")
	for _, rawLine := range strings.Split(s, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "---" {
			return true
		}
		if strings.HasPrefix(line, "[") {
			return false
		}
		eqIdx := strings.IndexByte(line, '=')
		colonIdx := strings.IndexByte(line, ':')
		if colonIdx >= 0 && (eqIdx < 0 || colonIdx < eqIdx) {
			return true
		}
		return false
	}
	return false
}

func (r *Registry) decodeAndMerge(raw map[string]any, format string, opts LoadOptions) error {
	f, err := decodeFile(raw)
	if err != nil {
		return fmt.Errorf("decoding schema %s: %w", format, err)
	}
	if err := Validate(f); err != nil {
		return err
	}
	if err := validateScope(opts.Source, f, opts); err != nil {
		return err
	}
	if err := r.validateNoLockedOverride(opts.Source, f, opts); err != nil {
		return err
	}
	r.merge(f, opts.Source, opts)
	return nil
}

type collectedFile struct {
	source string
	file   *File
}

// LoadFile reads, validates, and merges a .borrow.toml, .borrow.yaml, or
// .borrow.yml file from disk into r, dispatching by file extension.
// If the file specifies `includes`, each referenced file (or glob pattern,
// resolved relative to the file's directory) is loaded first in sorted order
// with cycle protection, and the parent file's entries merge on top.
func (r *Registry) LoadFile(path string) error {
	return r.LoadFileWithOptions(path, LoadOptions{})
}

// LoadFileWithOptions reads, validates, enforces opts (propagated through all
// transitive `includes`), and merges a schema file from disk into r.
func (r *Registry) LoadFileWithOptions(path string, opts LoadOptions) error {
	var files []collectedFile
	if err := r.collectFilesWithVisited(path, make(map[string]bool), opts, &files); err != nil {
		return err
	}
	for _, cf := range files {
		r.merge(cf.file, cf.source, opts)
	}
	return nil
}

func (r *Registry) collectFilesWithVisited(path string, active map[string]bool, opts LoadOptions, out *[]collectedFile) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = filepath.Clean(path)
	}
	if active[absPath] {
		return fmt.Errorf("loading schema file %q: include cycle detected", path)
	}
	active[absPath] = true
	defer delete(active, absPath)

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading schema file %q: %w", path, err)
	}
	var raw map[string]any
	var format string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		format = "YAML"
		raw, err = parseYAML(data)
	case ".toml":
		format = "TOML"
		raw, err = parseTOML(data)
	default:
		if looksLikeYAML(data) {
			format = "YAML"
			raw, err = parseYAML(data)
		} else {
			format = "TOML"
			raw, err = parseTOML(data)
		}
	}
	if err != nil {
		return fmt.Errorf("loading schema file %q: parsing schema %s: %w", path, format, err)
	}
	f, err := decodeFile(raw)
	if err != nil {
		return fmt.Errorf("loading schema file %q: decoding schema %s: %w", path, format, err)
	}
	if err := Validate(f); err != nil {
		return fmt.Errorf("loading schema file %q: %w", path, err)
	}
	if err := validateScope(path, f, opts); err != nil {
		return err
	}
	if err := r.validateNoLockedOverride(path, f, opts); err != nil {
		return err
	}

	baseDir := filepath.Dir(path)
	for _, inc := range f.Includes {
		pattern := inc
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(baseDir, pattern)
		}
		if hasGlobMeta(pattern) {
			matches, globErr := filepath.Glob(pattern)
			if globErr != nil {
				return fmt.Errorf("loading schema file %q: invalid include glob %q: %w", path, inc, globErr)
			}
			sort.Strings(matches)
			for _, m := range matches {
				if err := r.collectFilesWithVisited(m, active, opts, out); err != nil {
					return err
				}
			}
			continue
		}
		if err := r.collectFilesWithVisited(pattern, active, opts, out); err != nil {
			return err
		}
	}

	*out = append(*out, collectedFile{source: path, file: f})
	return nil
}

func validateScope(source string, f *File, opts LoadOptions) error {
	if f == nil || opts.SkipOutOfModule || (opts.AllowedModule == "" && opts.AllowedPackage == "") {
		return nil
	}
	pkgPaths := make([]string, 0, len(f.Packages))
	for pkgPath := range f.Packages {
		pkgPaths = append(pkgPaths, pkgPath)
	}
	sort.Strings(pkgPaths)

	for _, pkgPath := range pkgPaths {
		if opts.allowsPackage(pkgPath) {
			continue
		}
		sym := firstAnnotatedSymbol(pkgPath, f.Packages[pkgPath])
		if opts.AllowedModule != "" {
			if source != "" {
				return fmt.Errorf("loading schema file %q: dependency schema for module %q cannot annotate %s (outside module %q)", source, opts.AllowedModule, sym, opts.AllowedModule)
			}
			return fmt.Errorf("dependency schema for module %q cannot annotate %s (outside module %q)", opts.AllowedModule, sym, opts.AllowedModule)
		}
		if source != "" {
			return fmt.Errorf("loading schema file %q: dependency schema for package %q cannot annotate %s (outside package %q)", source, opts.AllowedPackage, sym, opts.AllowedPackage)
		}
		return fmt.Errorf("dependency schema for package %q cannot annotate %s (outside package %q)", opts.AllowedPackage, sym, opts.AllowedPackage)
	}
	return nil
}

func (r *Registry) validateNoLockedOverride(source string, f *File, opts LoadOptions) error {
	if !opts.ForbidOverrideLocked || f == nil || r == nil || len(r.locked) == 0 {
		return nil
	}
	pkgPaths := make([]string, 0, len(f.Packages))
	for pkgPath := range f.Packages {
		pkgPaths = append(pkgPaths, pkgPath)
	}
	sort.Strings(pkgPaths)

	formatErr := func(kind, pkgPath, name, producerLoc string) error {
		sym := fmt.Sprintf("%s %s.%s", kind, pkgPath, name)
		if source != "" {
			return fmt.Errorf("loading schema file %q: consumer schema cannot override producer-defined %s (declared in %s)", source, sym, producerLoc)
		}
		return fmt.Errorf("consumer schema cannot override producer-defined %s (declared in %s)", sym, producerLoc)
	}

	for _, pkgPath := range pkgPaths {
		spec := f.Packages[pkgPath]
		if len(spec.Types) > 0 {
			names := make([]string, 0, len(spec.Types))
			for name := range spec.Types {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				if loc, locked := r.locked[lockedSymbolKey("type", pkgPath, name)]; locked && !sameSchemaSource(loc, source) {
					return formatErr("type", pkgPath, name, loc)
				}
			}
		}
		if len(spec.Functions) > 0 {
			names := make([]string, 0, len(spec.Functions))
			for name := range spec.Functions {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				if loc, locked := r.locked[lockedSymbolKey("func", pkgPath, name)]; locked && !sameSchemaSource(loc, source) {
					return formatErr("func", pkgPath, name, loc)
				}
			}
		}
		if len(spec.Methods) > 0 {
			names := make([]string, 0, len(spec.Methods))
			for name := range spec.Methods {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				if loc, locked := r.locked[lockedSymbolKey("method", pkgPath, name)]; locked && !sameSchemaSource(loc, source) {
					return formatErr("method", pkgPath, name, loc)
				}
			}
		}
	}
	return nil
}

func (o LoadOptions) allowsPackage(pkgPath string) bool {
	if o.AllowedModule == "" && o.AllowedPackage == "" {
		return true
	}
	if o.AllowedModule != "" {
		if o.PackageModule != nil {
			if mod, ok := o.PackageModule(pkgPath); ok {
				return mod == o.AllowedModule
			}
		}
		if !moduleContainsPath(o.AllowedModule, pkgPath) {
			return false
		}
		for _, other := range o.OtherModules {
			if other == "" || other == o.AllowedModule {
				continue
			}
			if len(other) > len(o.AllowedModule) && moduleContainsPath(other, pkgPath) {
				return false
			}
		}
		if o.AllowedModuleDir != "" && pkgPath != o.AllowedModule {
			rel := strings.TrimPrefix(pkgPath, o.AllowedModule+"/")
			if hasNestedGoMod(o.AllowedModuleDir, rel) {
				return false
			}
		}
		return true
	}
	return pkgPath == o.AllowedPackage
}

func moduleContainsPath(modPath, pkgPath string) bool {
	return pkgPath == modPath || strings.HasPrefix(pkgPath, modPath+"/")
}

func hasNestedGoMod(modDir, relImportPath string) bool {
	if modDir == "" || relImportPath == "" {
		return false
	}
	cur := modDir
	for _, seg := range strings.Split(relImportPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		cur = filepath.Join(cur, seg)
		if info, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func firstAnnotatedSymbol(pkgPath string, spec PackageSpec) string {
	if len(spec.Types) > 0 {
		names := make([]string, 0, len(spec.Types))
		for name := range spec.Types {
			names = append(names, name)
		}
		sort.Strings(names)
		return fmt.Sprintf("type %s.%s", pkgPath, names[0])
	}
	if len(spec.Functions) > 0 {
		names := make([]string, 0, len(spec.Functions))
		for name := range spec.Functions {
			names = append(names, name)
		}
		sort.Strings(names)
		return fmt.Sprintf("func %s.%s", pkgPath, names[0])
	}
	if len(spec.Methods) > 0 {
		names := make([]string, 0, len(spec.Methods))
		for name := range spec.Methods {
			names = append(names, name)
		}
		sort.Strings(names)
		return fmt.Sprintf("method %s.%s", pkgPath, names[0])
	}
	return fmt.Sprintf("package %q", pkgPath)
}

func hasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

func isSchemaFileName(name string) bool {
	switch name {
	case "borrow.toml", "borrow.yaml", "borrow.yml":
		return true
	}
	return strings.HasSuffix(name, ".borrow.toml") ||
		strings.HasSuffix(name, ".borrow.yaml") ||
		strings.HasSuffix(name, ".borrow.yml")
}

// LoadDir loads all matching schema files (borrow.toml, borrow.yaml,
// borrow.yml, *.borrow.toml, *.borrow.yaml, *.borrow.yml) directly inside dir
// in deterministic sorted order, merging each into r.
func (r *Registry) LoadDir(dir string) error {
	return r.LoadDirWithOptions(dir, LoadOptions{})
}

// LoadDirWithOptions loads all matching schema files directly inside dir in
// deterministic sorted order, applying opts to each file and its includes.
func (r *Registry) LoadDirWithOptions(dir string, opts LoadOptions) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading schema directory %q: %w", dir, err)
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if isSchemaFileName(entry.Name()) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := r.LoadFileWithOptions(p, opts); err != nil {
			return err
		}
	}
	return nil
}

// LoadDirRecursive walks dir and all nested subdirectories, loading every
// matching schema file in deterministic sorted path order and merging each into r.
func (r *Registry) LoadDirRecursive(dir string) error {
	return r.LoadDirRecursiveWithOptions(dir, LoadOptions{})
}

// LoadDirRecursiveWithOptions walks dir and all nested subdirectories, loading
// every matching schema file in deterministic sorted path order with opts.
func (r *Registry) LoadDirRecursiveWithOptions(dir string, opts LoadOptions) error {
	var paths []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if isSchemaFileName(d.Name()) {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walking schema directory %q: %w", dir, err)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := r.LoadFileWithOptions(p, opts); err != nil {
			return err
		}
	}
	return nil
}

// DiscoverDir loads any schema files present in dir using the same matching
// rules as LoadDir, silently returning nil if dir does not exist.
func (r *Registry) DiscoverDir(dir string) error {
	return r.DiscoverDirWithOptions(dir, LoadOptions{})
}

// DiscoverDirWithOptions loads any schema files present in dir with opts,
// silently returning nil if dir does not exist.
func (r *Registry) DiscoverDirWithOptions(dir string, opts LoadOptions) error {
	err := r.LoadDirWithOptions(dir, opts)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DiscoverDirRecursive loads any schema files present anywhere under dir
// (including subdirectories), silently returning nil if dir does not exist.
func (r *Registry) DiscoverDirRecursive(dir string) error {
	return r.DiscoverDirRecursiveWithOptions(dir, LoadOptions{})
}

// DiscoverDirRecursiveWithOptions loads any schema files present anywhere under
// dir with opts, silently returning nil if dir does not exist.
func (r *Registry) DiscoverDirRecursiveWithOptions(dir string, opts LoadOptions) error {
	err := r.LoadDirRecursiveWithOptions(dir, opts)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func decodeFile(raw map[string]any) (*File, error) {
	f := &File{
		Packages: make(map[string]PackageSpec),
	}
	for k, v := range raw {
		switch k {
		case "version":
			switch tv := v.(type) {
			case string:
				f.Version = tv
			case int64:
				f.Version = strconv.FormatInt(tv, 10)
			default:
				return nil, fmt.Errorf("version must be a string")
			}
		case "includes":
			arr, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("includes must be an array of strings")
			}
			f.Includes = make([]string, 0, len(arr))
			for i, item := range arr {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return nil, fmt.Errorf("includes[%d] must be a non-empty string", i)
				}
				f.Includes = append(f.Includes, s)
			}
		case "policies":
			rules, err := decodePolicies(v)
			if err != nil {
				return nil, err
			}
			f.Policies = rules
		case "packages":
			pkgsMap, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("packages must be a table")
			}
			for pkgPath, pv := range pkgsMap {
				pkgTbl, ok := pv.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("package %q must be a table", pkgPath)
				}
				ps, err := decodePackageSpec(pkgPath, pkgTbl)
				if err != nil {
					return nil, err
				}
				f.Packages[pkgPath] = ps
			}
		default:
			return nil, fmt.Errorf("unknown top-level key %q", k)
		}
	}
	return f, nil
}

func decodePackageSpec(pkgPath string, raw map[string]any) (PackageSpec, error) {
	ps := PackageSpec{}
	for k, v := range raw {
		sub, ok := v.(map[string]any)
		if !ok {
			return ps, fmt.Errorf("package %q.%s must be a table", pkgPath, k)
		}
		switch k {
		case "types":
			ps.Types = make(map[string]TypeSpec, len(sub))
			for name, tv := range sub {
				tbl, ok := tv.(map[string]any)
				if !ok {
					return ps, fmt.Errorf("package %q type %q must be a table", pkgPath, name)
				}
				ts, err := decodeTypeSpec(pkgPath, name, tbl)
				if err != nil {
					return ps, err
				}
				ps.Types[name] = ts
			}
		case "functions":
			ps.Functions = make(map[string]FuncSpec, len(sub))
			for name, fv := range sub {
				tbl, ok := fv.(map[string]any)
				if !ok {
					return ps, fmt.Errorf("package %q func %q must be a table", pkgPath, name)
				}
				fs, err := decodeFuncSpec(pkgPath, "func "+name, tbl)
				if err != nil {
					return ps, err
				}
				ps.Functions[name] = fs
			}
		case "methods":
			ps.Methods = make(map[string]FuncSpec, len(sub))
			for name, mv := range sub {
				tbl, ok := mv.(map[string]any)
				if !ok {
					return ps, fmt.Errorf("package %q method %q must be a table", pkgPath, name)
				}
				ms, err := decodeFuncSpec(pkgPath, "method "+name, tbl)
				if err != nil {
					return ps, err
				}
				ps.Methods[name] = ms
			}
		default:
			return ps, fmt.Errorf("package %q: unknown section %q", pkgPath, k)
		}
	}
	return ps, nil
}

func decodeTypeSpec(pkgPath, name string, raw map[string]any) (TypeSpec, error) {
	var ts TypeSpec
	for k, v := range raw {
		switch k {
		case "mode":
			s, ok := v.(string)
			if !ok {
				return ts, fmt.Errorf("package %q type %q: mode must be a string", pkgPath, name)
			}
			ts.Mode = Mode(s)
		case "must_drop":
			b, ok := v.(bool)
			if !ok {
				return ts, fmt.Errorf("package %q type %q: must_drop must be a boolean", pkgPath, name)
			}
			ts.MustDrop = b
		case "drop_methods":
			arr, ok := v.([]any)
			if !ok {
				return ts, fmt.Errorf("package %q type %q: drop_methods must be an array", pkgPath, name)
			}
			ts.DropMethods = make([]string, len(arr))
			for i, elem := range arr {
				s, ok := elem.(string)
				if !ok {
					return ts, fmt.Errorf("package %q type %q: drop_methods[%d] must be a string", pkgPath, name, i)
				}
				ts.DropMethods[i] = s
			}
		case "doc":
			s, ok := v.(string)
			if !ok {
				return ts, fmt.Errorf("package %q type %q: doc must be a string", pkgPath, name)
			}
			ts.Doc = s
		default:
			return ts, fmt.Errorf("package %q type %q: unknown field %q", pkgPath, name, k)
		}
	}
	return ts, nil
}

func decodeFuncSpec(pkgPath, label string, raw map[string]any) (FuncSpec, error) {
	var fs FuncSpec
	for k, v := range raw {
		switch k {
		case "receiver":
			s, ok := v.(string)
			if !ok {
				return fs, fmt.Errorf("package %q %s: receiver must be a string", pkgPath, label)
			}
			fs.Receiver = Mode(s)
		case "params":
			arr, ok := v.([]any)
			if !ok {
				return fs, fmt.Errorf("package %q %s: params must be an array", pkgPath, label)
			}
			fs.Params = make([]ParamSpec, len(arr))
			for i, elem := range arr {
				ps, err := decodeParamSpec(pkgPath, label, i, elem)
				if err != nil {
					return fs, err
				}
				fs.Params[i] = ps
			}
		case "returns":
			arr, ok := v.([]any)
			if !ok {
				return fs, fmt.Errorf("package %q %s: returns must be an array", pkgPath, label)
			}
			fs.Returns = make([]ReturnSpec, len(arr))
			for i, elem := range arr {
				rs, err := decodeReturnSpec(pkgPath, label, i, elem)
				if err != nil {
					return fs, err
				}
				fs.Returns[i] = rs
			}
		case "doc":
			s, ok := v.(string)
			if !ok {
				return fs, fmt.Errorf("package %q %s: doc must be a string", pkgPath, label)
			}
			fs.Doc = s
		default:
			return fs, fmt.Errorf("package %q %s: unknown field %q", pkgPath, label, k)
		}
	}
	return fs, nil
}

func decodeParamSpec(pkgPath, label string, idx int, v any) (ParamSpec, error) {
	switch val := v.(type) {
	case string:
		return ParamSpec{Mode: Mode(val)}, nil
	case map[string]any:
		var ps ParamSpec
		for k, fv := range val {
			switch k {
			case "mode":
				s, ok := fv.(string)
				if !ok {
					return ps, fmt.Errorf("package %q %s param[%d]: mode must be a string", pkgPath, label, idx)
				}
				ps.Mode = Mode(s)
			case "lifetime":
				s, ok := fv.(string)
				if !ok {
					return ps, fmt.Errorf("package %q %s param[%d]: lifetime must be a string", pkgPath, label, idx)
				}
				ps.Lifetime = s
			case "escapes":
				b, ok := fv.(bool)
				if !ok {
					return ps, fmt.Errorf("package %q %s param[%d]: escapes must be a boolean", pkgPath, label, idx)
				}
				ps.Escapes = b
			case "variadic":
				b, ok := fv.(bool)
				if !ok {
					return ps, fmt.Errorf("package %q %s param[%d]: variadic must be a boolean", pkgPath, label, idx)
				}
				ps.Variadic = b
			default:
				return ps, fmt.Errorf("package %q %s param[%d]: unknown field %q", pkgPath, label, idx, k)
			}
		}
		return ps, nil
	default:
		return ParamSpec{}, fmt.Errorf("package %q %s param[%d]: must be a mode string or inline table", pkgPath, label, idx)
	}
}

func decodeReturnSpec(pkgPath, label string, idx int, v any) (ReturnSpec, error) {
	switch val := v.(type) {
	case string:
		return ReturnSpec{Mode: Mode(val)}, nil
	case map[string]any:
		var rs ReturnSpec
		for k, fv := range val {
			switch k {
			case "mode":
				s, ok := fv.(string)
				if !ok {
					return rs, fmt.Errorf("package %q %s return[%d]: mode must be a string", pkgPath, label, idx)
				}
				rs.Mode = Mode(s)
			case "borrows_from":
				s, ok := fv.(string)
				if !ok {
					return rs, fmt.Errorf("package %q %s return[%d]: borrows_from must be a string", pkgPath, label, idx)
				}
				rs.BorrowsFrom = s
			default:
				return rs, fmt.Errorf("package %q %s return[%d]: unknown field %q", pkgPath, label, idx, k)
			}
		}
		return rs, nil
	default:
		return ReturnSpec{}, fmt.Errorf("package %q %s return[%d]: must be a mode string or inline table", pkgPath, label, idx)
	}
}

func (r *Registry) merge(f *File, source string, opts LoadOptions) {
	if r.origins == nil {
		r.origins = make(map[string]string)
	}
	if r.userPackages == nil {
		r.userPackages = make(map[string]bool)
	}
	for pkgPath, pkgSpec := range f.Packages {
		if opts.SkipOutOfModule && !opts.allowsPackage(pkgPath) {
			continue
		}
		if source != embeddedStdlibSource {
			r.userPackages[pkgPath] = true
		}
		dst, ok := r.packages[pkgPath]
		if !ok {
			dst = &PackageSpec{
				Types:     make(map[string]TypeSpec),
				Functions: make(map[string]FuncSpec),
				Methods:   make(map[string]FuncSpec),
			}
			r.packages[pkgPath] = dst
		}
		for name, ts := range pkgSpec.Types {
			k := lockedSymbolKey("type", pkgPath, name)
			if opts.ForbidOverrideLocked {
				if _, locked := r.locked[k]; locked {
					continue
				}
			}
			dst.Types[name] = cloneTypeSpec(ts)
			if source != "" {
				r.origins[k] = source
			}
		}
		for name, fs := range pkgSpec.Functions {
			k := lockedSymbolKey("func", pkgPath, name)
			if opts.ForbidOverrideLocked {
				if _, locked := r.locked[k]; locked {
					continue
				}
			}
			dst.Functions[name] = cloneFuncSpec(fs)
			if source != "" {
				r.origins[k] = source
			}
		}
		for name, ms := range pkgSpec.Methods {
			k := lockedSymbolKey("method", pkgPath, name)
			if opts.ForbidOverrideLocked {
				if _, locked := r.locked[k]; locked {
					continue
				}
			}
			if alt, ok := alternateMethodSpelling(name); ok {
				delete(dst.Methods, alt)
			}
			dst.Methods[name] = cloneFuncSpec(ms)
			if source != "" {
				r.origins[k] = source
			}
		}
	}
	if !opts.IgnorePolicies {
		for _, pr := range f.Policies {
			r.policies = append(r.policies, clonePolicyRule(pr))
		}
	}
}

func cloneTypeSpec(ts TypeSpec) TypeSpec {
	if ts.DropMethods != nil {
		cp := make([]string, len(ts.DropMethods))
		copy(cp, ts.DropMethods)
		ts.DropMethods = cp
	}
	return ts
}

func cloneFuncSpec(fs FuncSpec) FuncSpec {
	if fs.Params != nil {
		cp := make([]ParamSpec, len(fs.Params))
		copy(cp, fs.Params)
		fs.Params = cp
	}
	if fs.Returns != nil {
		cp := make([]ReturnSpec, len(fs.Returns))
		copy(cp, fs.Returns)
		fs.Returns = cp
	}
	return fs
}

// Clone returns a deep copy of r so callers can extend or overlay entries
// without mutating the original Registry.
func (r *Registry) Clone() *Registry {
	cp := NewRegistry()
	if r == nil {
		return cp
	}
	for pkgPath, pkgSpec := range r.packages {
		dst := &PackageSpec{
			Types:     make(map[string]TypeSpec, len(pkgSpec.Types)),
			Functions: make(map[string]FuncSpec, len(pkgSpec.Functions)),
			Methods:   make(map[string]FuncSpec, len(pkgSpec.Methods)),
		}
		for name, ts := range pkgSpec.Types {
			dst.Types[name] = cloneTypeSpec(ts)
		}
		for name, fs := range pkgSpec.Functions {
			dst.Functions[name] = cloneFuncSpec(fs)
		}
		for name, ms := range pkgSpec.Methods {
			dst.Methods[name] = cloneFuncSpec(ms)
		}
		cp.packages[pkgPath] = dst
	}
	if len(r.policies) > 0 {
		cp.policies = make([]PolicyRule, len(r.policies))
		for i, pr := range r.policies {
			cp.policies[i] = clonePolicyRule(pr)
		}
	}
	for k, v := range r.origins {
		cp.origins[k] = v
	}
	for k, v := range r.locked {
		cp.locked[k] = v
	}
	for k, v := range r.userPackages {
		cp.userPackages[k] = v
	}
	return cp
}

// MergeFileIfAbsent merges symbols from f into r without overwriting any
// symbol already registered in r. Policies in f are not merged.
func (r *Registry) MergeFileIfAbsent(f *File) {
	if r == nil || f == nil {
		return
	}
	for pkgPath, pkgSpec := range f.Packages {
		dst, ok := r.packages[pkgPath]
		if !ok {
			dst = &PackageSpec{
				Types:     make(map[string]TypeSpec),
				Functions: make(map[string]FuncSpec),
				Methods:   make(map[string]FuncSpec),
			}
			r.packages[pkgPath] = dst
		}
		for name, ts := range pkgSpec.Types {
			if _, exists := dst.Types[name]; !exists {
				dst.Types[name] = cloneTypeSpec(ts)
			}
		}
		for name, fs := range pkgSpec.Functions {
			if _, exists := dst.Functions[name]; !exists {
				dst.Functions[name] = cloneFuncSpec(fs)
			}
		}
		for name, ms := range pkgSpec.Methods {
			if _, exists := dst.Methods[name]; exists {
				continue
			}
			if alt, ok := alternateMethodSpelling(name); ok {
				if _, exists := dst.Methods[alt]; exists {
					continue
				}
			}
			dst.Methods[name] = cloneFuncSpec(ms)
		}
	}
}

// PackageSpec returns a defensive copy of the merged PackageSpec for pkgPath,
// if registered in r.
func (r *Registry) PackageSpec(pkgPath string) (PackageSpec, bool) {
	if r == nil {
		return PackageSpec{}, false
	}
	pkg, ok := r.packages[pkgPath]
	if !ok {
		return PackageSpec{}, false
	}
	cp := PackageSpec{
		Types:     make(map[string]TypeSpec, len(pkg.Types)),
		Functions: make(map[string]FuncSpec, len(pkg.Functions)),
		Methods:   make(map[string]FuncSpec, len(pkg.Methods)),
	}
	for name, ts := range pkg.Types {
		cp.Types[name] = cloneTypeSpec(ts)
	}
	for name, fs := range pkg.Functions {
		cp.Functions[name] = cloneFuncSpec(fs)
	}
	for name, ms := range pkg.Methods {
		cp.Methods[name] = cloneFuncSpec(ms)
	}
	return cp, true
}

// Packages returns a sorted list of package import paths registered in r.
func (r *Registry) Packages() []string {
	out := make([]string, 0, len(r.packages))
	for pkg := range r.packages {
		out = append(out, pkg)
	}
	sort.Strings(out)
	return out
}

// UserPackages returns a sorted list of package import paths declared in
// non-stdlib schemas (workspace, explicit -schema, producer, or inline directives).
func (r *Registry) UserPackages() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.userPackages))
	for pkg, ok := range r.userPackages {
		if ok {
			out = append(out, pkg)
		}
	}
	sort.Strings(out)
	return out
}

// LookupType returns the TypeSpec for pkgPath.typeName, if registered.
func (r *Registry) LookupType(pkgPath, typeName string) (TypeSpec, bool) {
	pkg, ok := r.packages[pkgPath]
	if !ok {
		return TypeSpec{}, false
	}
	ts, ok := pkg.Types[typeName]
	if !ok {
		return TypeSpec{}, false
	}
	return cloneTypeSpec(ts), true
}

// LookupFunc returns the FuncSpec for pkgPath.funcName, if registered.
func (r *Registry) LookupFunc(pkgPath, funcName string) (FuncSpec, bool) {
	pkg, ok := r.packages[pkgPath]
	if !ok {
		return FuncSpec{}, false
	}
	fs, ok := pkg.Functions[funcName]
	if !ok {
		return FuncSpec{}, false
	}
	return cloneFuncSpec(fs), true
}

// LookupMethod returns the FuncSpec for a method on recvTypeName in pkgPath.
// It first checks the exact pointer or value receiver notation ("(*T).M" when
// isPtr is true, "(T).M" when isPtr is false) and falls back to the alternate
// receiver form if not found.
func (r *Registry) LookupMethod(pkgPath, recvTypeName string, isPtr bool, methodName string) (FuncSpec, bool) {
	pkg, ok := r.packages[pkgPath]
	if !ok {
		return FuncSpec{}, false
	}
	if strings.HasPrefix(recvTypeName, "*") {
		recvTypeName = strings.TrimPrefix(recvTypeName, "*")
		isPtr = true
	}

	ptrKey := fmt.Sprintf("(*%s).%s", recvTypeName, methodName)
	valKey := fmt.Sprintf("(%s).%s", recvTypeName, methodName)

	primary, fallback := valKey, ptrKey
	if isPtr {
		primary, fallback = ptrKey, valKey
	}

	if ms, ok := pkg.Methods[primary]; ok {
		return cloneFuncSpec(ms), true
	}
	if ms, ok := pkg.Methods[fallback]; ok {
		return cloneFuncSpec(ms), true
	}
	return FuncSpec{}, false
}

// Validate checks that a parsed schema File conforms to version "1" rules:
// valid version, valid ownership modes, and valid borrows_from references.
func Validate(f *File) error {
	if f == nil {
		return fmt.Errorf("schema file is nil")
	}
	if f.Version != "1" {
		return fmt.Errorf("unsupported schema version %q (expected \"1\")", f.Version)
	}
	if err := validatePolicies(f.Policies); err != nil {
		return err
	}
	for pkgPath, pkg := range f.Packages {
		if strings.TrimSpace(pkgPath) == "" {
			return fmt.Errorf("package path must not be empty")
		}
		if len(pkg.Types) == 0 && len(pkg.Functions) == 0 && len(pkg.Methods) == 0 {
			return fmt.Errorf("package %q: schema section must declare at least one type, function, or method", pkgPath)
		}
		for typeName, ts := range pkg.Types {
			if strings.TrimSpace(typeName) == "" {
				return fmt.Errorf("package %q: type name must not be empty", pkgPath)
			}
			if !ts.Mode.IsValid() {
				return fmt.Errorf("package %q type %q: invalid mode %q", pkgPath, typeName, ts.Mode)
			}
			for i, dm := range ts.DropMethods {
				if strings.TrimSpace(dm) == "" {
					return fmt.Errorf("package %q type %q: drop_methods[%d] must not be empty", pkgPath, typeName, i)
				}
			}
		}
		for funcName, fs := range pkg.Functions {
			if strings.TrimSpace(funcName) == "" {
				return fmt.Errorf("package %q: function name must not be empty", pkgPath)
			}
			if fs.Receiver != "" {
				return fmt.Errorf("package %q func %q: package function must not specify a receiver mode", pkgPath, funcName)
			}
			if err := validateFuncSpec(pkgPath, "func "+funcName, fs, false); err != nil {
				return err
			}
		}
		seenCanonicalMethods := make(map[string]string, len(pkg.Methods))
		methodKeys := make([]string, 0, len(pkg.Methods))
		for methodKey := range pkg.Methods {
			methodKeys = append(methodKeys, methodKey)
		}
		sort.Strings(methodKeys)
		for _, methodKey := range methodKeys {
			ms := pkg.Methods[methodKey]
			if strings.TrimSpace(methodKey) == "" {
				return fmt.Errorf("package %q: method key must not be empty", pkgPath)
			}
			canon := canonicalMethodName(methodKey)
			if prev, dup := seenCanonicalMethods[canon]; dup {
				return fmt.Errorf("package %q: duplicate method %q (same receiver/method identity as %q)", pkgPath, methodKey, prev)
			}
			seenCanonicalMethods[canon] = methodKey
			if ms.Receiver != "" && !ms.Receiver.IsValid() {
				return fmt.Errorf("package %q method %q: invalid receiver mode %q", pkgPath, methodKey, ms.Receiver)
			}
			if err := validateFuncSpec(pkgPath, "method "+methodKey, ms, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateFuncSpec(pkgPath, label string, fs FuncSpec, isMethod bool) error {
	for i, p := range fs.Params {
		if !p.Mode.IsValid() {
			return fmt.Errorf("package %q %s param[%d]: invalid mode %q", pkgPath, label, i, p.Mode)
		}
		if p.Variadic && i != len(fs.Params)-1 {
			return fmt.Errorf("package %q %s param[%d]: only the last parameter may be variadic", pkgPath, label, i)
		}
	}
	for i, ret := range fs.Returns {
		if !ret.Mode.IsValid() {
			return fmt.Errorf("package %q %s return[%d]: invalid mode %q", pkgPath, label, i, ret.Mode)
		}
		if ret.BorrowsFrom != "" && ret.Mode != ModeRef && ret.Mode != ModeMut && ret.Mode != ModeOwned {
			return fmt.Errorf("package %q %s return[%d]: borrows_from is only valid on ref, mut, or owned returns (got mode %q)", pkgPath, label, i, ret.Mode)
		}
		if err := validateBorrowsFrom(ret.BorrowsFrom, len(fs.Params), isMethod); err != nil {
			return fmt.Errorf("package %q %s return[%d]: %w", pkgPath, label, i, err)
		}
	}
	return nil
}

func validateBorrowsFrom(bf string, numParams int, isMethod bool) error {
	if bf == "" {
		return nil
	}
	if bf == "receiver" {
		if !isMethod {
			return fmt.Errorf("borrows_from \"receiver\" is only valid on methods")
		}
		return nil
	}
	if strings.HasPrefix(bf, "param:") {
		idxStr := strings.TrimPrefix(bf, "param:")
		if idxStr == "" {
			return fmt.Errorf("invalid borrows_from %q: missing parameter index", bf)
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			return fmt.Errorf("invalid borrows_from %q: parameter index must be a non-negative integer", bf)
		}
		if idx >= numParams {
			return fmt.Errorf("invalid borrows_from %q: parameter index %d out of range (function has %d params)", bf, idx, numParams)
		}
		return nil
	}
	return fmt.Errorf("invalid borrows_from %q (expected \"\", \"receiver\", or \"param:<n>\")", bf)
}
