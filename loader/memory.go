package loader

import (
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"io"
	"strings"
)

// SourceFile is an in-memory Go source file.
type SourceFile struct {
	Name    string
	Content string
}

// ExportLookup returns compiler export data (a .a archive or .x file) for an
// import path, as accepted by go/importer.ForCompiler.
type ExportLookup func(importPath string) (io.ReadCloser, error)

// SourceError is a parse or type-check error at a position in an in-memory
// source file.
type SourceError struct {
	Pos     token.Position
	Message string
}

// LoadErrors lists every parse or type-check error found by LoadFromSources.
type LoadErrors []SourceError

func (e LoadErrors) Error() string {
	if len(e) == 0 {
		return "loader: no errors"
	}
	msg := fmt.Sprintf("%s: %s", e[0].Pos, e[0].Message)
	if len(e) > 1 {
		msg += fmt.Sprintf(" (and %d more errors)", len(e)-1)
	}
	return msg
}

// LoadFromSources parses and type-checks in-memory source files as package
// importPath, resolving imports only through lookup. It touches neither the
// filesystem nor `go list`, so it also runs under GOOS=js.
//
// If any file fails to parse or type-check, it returns a LoadErrors listing
// all errors found.
func LoadFromSources(importPath string, srcs []SourceFile, lookup ExportLookup) (*LoadedPackage, error) {
	if len(srcs) == 0 {
		return nil, errors.New("loader: no source files")
	}

	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(srcs))
	var loadErrs LoadErrors
	for _, src := range srcs {
		f, err := parser.ParseFile(fset, src.Name, src.Content, parser.ParseComments|parser.AllErrors)
		if err != nil {
			var list scanner.ErrorList
			if errors.As(err, &list) {
				for _, e := range list {
					loadErrs = append(loadErrs, SourceError{Pos: e.Pos, Message: e.Msg})
				}
			} else {
				loadErrs = append(loadErrs, SourceError{Message: err.Error()})
			}
			continue
		}
		files = append(files, f)
	}
	if len(loadErrs) > 0 {
		return nil, loadErrs
	}

	gcImp := importer.ForCompiler(fset, "gc", importer.Lookup(lookup))
	info := newTypesInfo()
	conf := types.Config{
		Importer:    &manifestImporter{gcImp: gcImp},
		FakeImportC: true,
		Error: func(err error) {
			var te types.Error
			if errors.As(err, &te) {
				loadErrs = append(loadErrs, SourceError{Pos: te.Fset.Position(te.Pos), Message: te.Msg})
				return
			}
			loadErrs = append(loadErrs, SourceError{Message: err.Error()})
		},
	}
	if importPath == "" {
		importPath = files[0].Name.Name
	}
	pkg, _ := conf.Check(importPath, fset, files, info)
	if len(loadErrs) > 0 {
		return nil, loadErrs
	}

	return &LoadedPackage{
		ImportPath:   importPath,
		Name:         pkg.Name(),
		ModuleMain:   true,
		Dependencies: sourceDependencies(files),
		Fset:         fset,
		Files:        files,
		Pkg:          pkg,
		Info:         info,
	}, nil
}

// sourceDependencies records each direct import of files. Imports whose first
// path element has no dot are treated as standard library packages.
func sourceDependencies(files []*ast.File) []DependencyInfo {
	var deps []DependencyInfo
	seen := make(map[string]bool)
	for _, path := range collectImports(files) {
		if seen[path] || path == "unsafe" || path == "C" {
			continue
		}
		seen[path] = true
		first, _, _ := strings.Cut(path, "/")
		deps = append(deps, DependencyInfo{
			ImportPath: path,
			Standard:   !strings.Contains(first, "."),
		})
	}
	return deps
}

func collectImports(files []*ast.File) []string {
	var out []string
	for _, f := range files {
		out = append(out, collectFileImports(f)...)
	}
	return out
}
