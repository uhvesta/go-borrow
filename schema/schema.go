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

// Registry stores merged ownership specifications and path policies across
// packages. Later loads override earlier ones on a per-symbol / per-path basis.
type Registry struct {
	packages map[string]*PackageSpec
	policies []PolicyRule
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		packages: make(map[string]*PackageSpec),
	}
}

// DefaultRegistry returns a Registry preloaded with the embedded Go standard
// library ownership specifications.
func DefaultRegistry() (*Registry, error) {
	reg := NewRegistry()
	if err := reg.LoadTOMLBytes(stdlibSchemaTOML); err != nil {
		return nil, fmt.Errorf("loading embedded stdlib schema: %w", err)
	}
	return reg, nil
}

// LoadTOMLBytes parses, validates, and merges a TOML schema document into r.
// Symbols defined in data override previously registered specs for the same
// package and symbol name.
func (r *Registry) LoadTOMLBytes(data []byte) error {
	raw, err := parseTOML(data)
	if err != nil {
		return fmt.Errorf("parsing schema TOML: %w", err)
	}
	return r.decodeAndMerge(raw, "TOML")
}

// LoadYAMLBytes parses, validates, and merges a YAML schema document into r.
// Symbols defined in data override previously registered specs for the same
// package and symbol name.
func (r *Registry) LoadYAMLBytes(data []byte) error {
	raw, err := parseYAML(data)
	if err != nil {
		return fmt.Errorf("parsing schema YAML: %w", err)
	}
	return r.decodeAndMerge(raw, "YAML")
}

// LoadBytes parses, validates, and merges a schema document (TOML or YAML)
// into r, auto-detecting the format from the content and defaulting to TOML.
func (r *Registry) LoadBytes(data []byte) error {
	if looksLikeYAML(data) {
		return r.LoadYAMLBytes(data)
	}
	return r.LoadTOMLBytes(data)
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

func (r *Registry) decodeAndMerge(raw map[string]any, format string) error {
	f, err := decodeFile(raw)
	if err != nil {
		return fmt.Errorf("decoding schema %s: %w", format, err)
	}
	if err := Validate(f); err != nil {
		return err
	}
	r.merge(f)
	return nil
}

// LoadFile reads, validates, and merges a .borrow.toml, .borrow.yaml, or
// .borrow.yml file from disk into r, dispatching by file extension.
// If the file specifies `includes`, each referenced file (or glob pattern,
// resolved relative to the file's directory) is loaded first in sorted order
// with cycle protection, and the parent file's entries merge on top.
func (r *Registry) LoadFile(path string) error {
	return r.loadFileWithVisited(path, make(map[string]bool))
}

func (r *Registry) loadFileWithVisited(path string, active map[string]bool) error {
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
				if err := r.loadFileWithVisited(m, active); err != nil {
					return err
				}
			}
			continue
		}
		if err := r.loadFileWithVisited(pattern, active); err != nil {
			return err
		}
	}

	r.merge(f)
	return nil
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
		if err := r.LoadFile(p); err != nil {
			return err
		}
	}
	return nil
}

// LoadDirRecursive walks dir and all nested subdirectories, loading every
// matching schema file in deterministic sorted path order and merging each into r.
func (r *Registry) LoadDirRecursive(dir string) error {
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
		if err := r.LoadFile(p); err != nil {
			return err
		}
	}
	return nil
}

// DiscoverDir loads any schema files present in dir using the same matching
// rules as LoadDir, silently returning nil if dir does not exist.
func (r *Registry) DiscoverDir(dir string) error {
	err := r.LoadDir(dir)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DiscoverDirRecursive loads any schema files present anywhere under dir
// (including subdirectories), silently returning nil if dir does not exist.
func (r *Registry) DiscoverDirRecursive(dir string) error {
	err := r.LoadDirRecursive(dir)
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

func (r *Registry) merge(f *File) {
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
			dst.Types[name] = cloneTypeSpec(ts)
		}
		for name, fs := range pkgSpec.Functions {
			dst.Functions[name] = cloneFuncSpec(fs)
		}
		for name, ms := range pkgSpec.Methods {
			dst.Methods[name] = cloneFuncSpec(ms)
		}
	}
	for _, pr := range f.Policies {
		r.policies = append(r.policies, clonePolicyRule(pr))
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

// Packages returns a sorted list of package import paths registered in r.
func (r *Registry) Packages() []string {
	out := make([]string, 0, len(r.packages))
	for pkg := range r.packages {
		out = append(out, pkg)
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
		for methodKey, ms := range pkg.Methods {
			if strings.TrimSpace(methodKey) == "" {
				return fmt.Errorf("package %q: method key must not be empty", pkgPath)
			}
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
