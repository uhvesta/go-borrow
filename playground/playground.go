// Package playground runs the borrow checker over a single in-memory Go file
// against a bundle of precompiled export data. It needs no filesystem and no
// `go list`, so the docs site can run it in the browser as WebAssembly.
package playground

import (
	"archive/zip"
	"bytes"
	"fmt"
	"go/token"
	"io"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/uhvesta/go-borrow/analyzer"
	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/loader"
)

// FileName is the name diagnostics use for the checked source file.
const FileName = "main.go"

// Bundle holds compiler export data for the packages a playground program
// may import, keyed by import path.
type Bundle struct {
	exports map[string][]byte
}

// OpenBundle reads a zip archive whose entries are named <importpath>.a or
// <importpath>.x and hold that package's compiler export data.
func OpenBundle(data []byte) (*Bundle, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("playground: open export bundle: %w", err)
	}
	b := &Bundle{exports: make(map[string][]byte, len(zr.File))}
	for _, zf := range zr.File {
		path, ok := strings.CutSuffix(zf.Name, ".a")
		if !ok {
			path, ok = strings.CutSuffix(zf.Name, ".x")
		}
		if !ok {
			continue
		}
		content, err := readZipFile(zf)
		if err != nil {
			return nil, err
		}
		b.exports[path] = content
	}
	return b, nil
}

func readZipFile(zf *zip.File) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, fmt.Errorf("playground: read %s: %w", zf.Name, err)
	}
	content, err := io.ReadAll(rc)
	closeErr := rc.Close()
	if err != nil {
		return nil, fmt.Errorf("playground: read %s: %w", zf.Name, err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("playground: read %s: %w", zf.Name, closeErr)
	}
	return content, nil
}

// Packages lists the import paths available to playground programs.
func (b *Bundle) Packages() []string {
	out := make([]string, 0, len(b.exports))
	for p := range b.exports {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (b *Bundle) lookup(path string) (io.ReadCloser, error) {
	data, ok := b.exports[path]
	if !ok {
		return nil, fmt.Errorf("package %q is not available in the playground", path)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// Options configures a playground check.
type Options struct {
	// StrictDrops reports E008 when a must_drop resource is not closed.
	StrictDrops bool `json:"strictDrops"`
}

// Note is a secondary location attached to a diagnostic.
type Note struct {
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Message string `json:"message"`
}

// Diagnostic is one borrow-checker finding, or one compile error when Code is
// empty.
type Diagnostic struct {
	Code     string `json:"code,omitempty"`
	Severity string `json:"severity"`
	Function string `json:"function,omitempty"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
	Message  string `json:"message"`
	Notes    []Note `json:"notes,omitempty"`
}

// Result is the outcome of checking one program.
type Result struct {
	// CompileErrors lists parse and type errors. When present, the borrow
	// checker did not run.
	CompileErrors []Diagnostic `json:"compileErrors,omitempty"`
	// Diagnostics lists borrow-checker findings.
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
	// Output is the findings rendered as the CLI prints them.
	Output string `json:"output"`
	// InternalError reports a failure of the checker itself.
	InternalError string `json:"internalError,omitempty"`
}

// Check type-checks src as package main and borrow-checks it.
func (b *Bundle) Check(src string, opts Options) (res Result) {
	defer func() {
		if r := recover(); r != nil {
			res = Result{InternalError: fmt.Sprintf("checker panic: %v\n\n%s", r, debug.Stack())}
		}
	}()

	pkg, err := loader.LoadFromSources("main", []loader.SourceFile{{Name: FileName, Content: src}}, b.lookup)
	if err != nil {
		loadErrs, ok := err.(loader.LoadErrors)
		if !ok {
			return Result{InternalError: err.Error()}
		}
		return compileErrorResult(loadErrs)
	}

	results, err := analyzer.CheckLoaded([]*loader.LoadedPackage{pkg}, analyzer.Config{StrictDrops: opts.StrictDrops})
	if err != nil {
		return Result{InternalError: err.Error()}
	}

	readFile := func(name string) ([]byte, error) {
		if name != FileName {
			return nil, fmt.Errorf("no source for %q", name)
		}
		return []byte(src), nil
	}
	var out strings.Builder
	for _, r := range results {
		for _, d := range r.Diagnostics {
			res.Diagnostics = append(res.Diagnostics, toDiagnostic(r.Fset, d))
			out.WriteString(d.FormatRustWithSource(r.Fset, readFile))
			out.WriteString("\n\n")
		}
	}
	res.Output = strings.TrimRight(out.String(), "\n")
	return res
}

func compileErrorResult(errs loader.LoadErrors) Result {
	var res Result
	var out strings.Builder
	for _, e := range errs {
		res.CompileErrors = append(res.CompileErrors, Diagnostic{
			Severity: "error",
			Line:     e.Pos.Line,
			Column:   e.Pos.Column,
			Message:  e.Message,
		})
		if e.Pos.IsValid() {
			fmt.Fprintf(&out, "%s:%d:%d: %s\n", FileName, e.Pos.Line, e.Pos.Column, e.Message)
		} else {
			fmt.Fprintf(&out, "%s\n", e.Message)
		}
	}
	res.Output = strings.TrimRight(out.String(), "\n")
	return res
}

func toDiagnostic(fset *token.FileSet, d borrowck.Diagnostic) Diagnostic {
	sev := d.Severity
	if sev == "" {
		sev = "error"
	}
	pd := Diagnostic{Code: d.Code, Severity: sev, Function: d.FuncName, Message: d.Message}
	pd.Line, pd.Column = position(fset, d.Pos)
	for _, n := range d.Notes {
		line, col := position(fset, n.Pos)
		pd.Notes = append(pd.Notes, Note{Line: line, Column: col, Message: n.Message})
	}
	return pd
}

func position(fset *token.FileSet, pos token.Pos) (line, col int) {
	if fset == nil || !pos.IsValid() {
		return 0, 0
	}
	p := fset.Position(pos)
	if p.Filename != FileName {
		return 0, 0
	}
	return p.Line, p.Column
}
