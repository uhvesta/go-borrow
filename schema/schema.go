// Package schema defines retroactive ownership and borrowing specifications
// for Go standard library and third-party packages.
//
// Users can author .borrow.json files to describe ownership modes, borrow
// lifetimes, and resource drop requirements for external packages without
// modifying their source code.
package schema

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

//go:embed stdlib.borrow.json
var stdlibSchemaJSON []byte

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
	Mode        Mode     `json:"mode"`
	MustDrop    bool     `json:"must_drop,omitempty"`
	DropMethods []string `json:"drop_methods,omitempty"`
	Doc         string   `json:"doc,omitempty"`
}

// ParamSpec describes ownership and borrowing semantics for a function or
// method parameter. In JSON it may be represented either as a shorthand mode
// string (e.g. "ref") or as an object with additional fields.
type ParamSpec struct {
	Mode     Mode   `json:"mode"`
	Lifetime string `json:"lifetime,omitempty"`
	Escapes  bool   `json:"escapes,omitempty"`
	Variadic bool   `json:"variadic,omitempty"`
}

// UnmarshalJSON decodes a ParamSpec from either a shorthand mode string or a
// full JSON object.
func (p *ParamSpec) UnmarshalJSON(data []byte) error {
	var shorthand string
	if err := json.Unmarshal(data, &shorthand); err == nil {
		*p = ParamSpec{Mode: Mode(shorthand)}
		return nil
	}
	type alias ParamSpec
	var full alias
	if err := json.Unmarshal(data, &full); err != nil {
		return fmt.Errorf("param spec must be a mode string or object: %w", err)
	}
	*p = ParamSpec(full)
	return nil
}

// MarshalJSON encodes a ParamSpec as a shorthand string when only Mode is set,
// or as a full JSON object otherwise.
func (p ParamSpec) MarshalJSON() ([]byte, error) {
	if p.Lifetime == "" && !p.Escapes && !p.Variadic {
		return json.Marshal(string(p.Mode))
	}
	type alias ParamSpec
	return json.Marshal(alias(p))
}

// ReturnSpec describes ownership and borrowing semantics for a function or
// method return value. In JSON it may be represented either as a shorthand
// mode string (e.g. "owned") or as an object specifying borrows_from.
type ReturnSpec struct {
	Mode        Mode   `json:"mode"`
	BorrowsFrom string `json:"borrows_from,omitempty"`
}

// UnmarshalJSON decodes a ReturnSpec from either a shorthand mode string or a
// full JSON object.
func (r *ReturnSpec) UnmarshalJSON(data []byte) error {
	var shorthand string
	if err := json.Unmarshal(data, &shorthand); err == nil {
		*r = ReturnSpec{Mode: Mode(shorthand)}
		return nil
	}
	type alias ReturnSpec
	var full alias
	if err := json.Unmarshal(data, &full); err != nil {
		return fmt.Errorf("return spec must be a mode string or object: %w", err)
	}
	*r = ReturnSpec(full)
	return nil
}

// MarshalJSON encodes a ReturnSpec as a shorthand string when BorrowsFrom is
// empty, or as a full JSON object otherwise.
func (r ReturnSpec) MarshalJSON() ([]byte, error) {
	if r.BorrowsFrom == "" {
		return json.Marshal(string(r.Mode))
	}
	type alias ReturnSpec
	return json.Marshal(alias(r))
}

// FuncSpec describes ownership and borrowing semantics for a package function
// or a method on a type.
type FuncSpec struct {
	Receiver Mode         `json:"receiver,omitempty"`
	Params   []ParamSpec  `json:"params,omitempty"`
	Returns  []ReturnSpec `json:"returns,omitempty"`
	Doc      string       `json:"doc,omitempty"`
}

// PackageSpec holds ownership specifications for all annotated symbols in a
// single Go package.
type PackageSpec struct {
	Types     map[string]TypeSpec `json:"types,omitempty"`
	Functions map[string]FuncSpec `json:"functions,omitempty"`
	Methods   map[string]FuncSpec `json:"methods,omitempty"`
}

// File represents a top-level .borrow.json schema document.
type File struct {
	Schema   string                 `json:"$schema,omitempty"`
	Version  string                 `json:"version"`
	Packages map[string]PackageSpec `json:"packages"`
}

// Registry stores merged ownership specifications across packages.
// Later loads override earlier ones on a per-symbol basis.
type Registry struct {
	packages map[string]*PackageSpec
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
	if err := reg.LoadBytes(stdlibSchemaJSON); err != nil {
		return nil, fmt.Errorf("loading embedded stdlib schema: %w", err)
	}
	return reg, nil
}

// LoadBytes parses, validates, and merges a .borrow.json document into r.
// Symbols defined in data override previously registered specs for the same
// package and symbol name.
func (r *Registry) LoadBytes(data []byte) error {
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("parsing schema JSON: %w", err)
	}
	if err := Validate(&f); err != nil {
		return err
	}
	r.merge(&f)
	return nil
}

// LoadFile reads, validates, and merges a .borrow.json file from disk into r.
func (r *Registry) LoadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading schema file %q: %w", path, err)
	}
	if err := r.LoadBytes(data); err != nil {
		return fmt.Errorf("loading schema file %q: %w", path, err)
	}
	return nil
}

// LoadDir loads all *.borrow.json files directly inside dir in lexicographical
// order, merging each into r.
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
		if strings.HasSuffix(entry.Name(), ".borrow.json") {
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
