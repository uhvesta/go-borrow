package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/ir"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type jsonNote struct {
	Position string `json:"position,omitempty"`
	Message  string `json:"message"`
}

type jsonDiag struct {
	Package  string     `json:"package"`
	Function string     `json:"function"`
	Code     string     `json:"code"`
	Severity string     `json:"severity"`
	Position string     `json:"position,omitempty"`
	Message  string     `json:"message"`
	Notes    []jsonNote `json:"notes,omitempty"`
}

func main() {
	var (
		schemaPaths stringList
		strictDrops bool
		dumpIR      bool
		jsonOut     bool
		noAuto      bool
		workDir     string
	)

	flag.Var(&schemaPaths, "schema", "path to a .borrow.toml/.borrow.yaml file or directory (repeatable)")
	flag.BoolVar(&strictDrops, "strict-drops", false, "report E008 errors when must_drop resources exit scope without being dropped")
	flag.BoolVar(&dumpIR, "dump-ir", false, "print the lowered CFG IR for each analyzed function")
	flag.BoolVar(&jsonOut, "json", false, "emit diagnostics as JSON")
	flag.BoolVar(&noAuto, "no-auto-schema", false, "disable automatic discovery of author-shipped and workspace schemas")
	flag.StringVar(&workDir, "dir", ".", "working directory for resolving Go packages and workspace schemas")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: go-borrow [flags] [packages...]\n\n")
		fmt.Fprintf(os.Stderr, "Static borrow checker for Go using generic ownership types and retroactive\n")
		fmt.Fprintf(os.Stderr, "TOML/YAML ownership schemas for stdlib and third-party libraries.\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	patterns := flag.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "go-borrow: resolve dir %q: %v\n", workDir, err)
		os.Exit(2)
	}

	pkgs, err := loader.LoadPackages(absWorkDir, patterns)
	if err != nil {
		fmt.Fprintf(os.Stderr, "go-borrow: load packages: %v\n", err)
		os.Exit(2)
	}

	// Build layered ownership schema registry:
	//   1. Built-in stdlib schema
	//   2. Author-shipped schemas in imported & target package directories
	//   3. Consumer workspace schemas (workDir and workDir/.borrow)
	//   4. Explicit -schema CLI flags (highest precedence)
	reg, err := schema.DefaultRegistry()
	if err != nil {
		fmt.Fprintf(os.Stderr, "go-borrow: load stdlib schema: %v\n", err)
		os.Exit(2)
	}

	if !noAuto {
		seenDirs := make(map[string]struct{})
		discover := func(dir string) error {
			if dir == "" {
				return nil
			}
			clean := filepath.Clean(dir)
			if _, ok := seenDirs[clean]; ok {
				return nil
			}
			seenDirs[clean] = struct{}{}
			return reg.DiscoverDir(clean)
		}

		// Author-shipped schemas in imported dependencies first, then target packages.
		for _, pkg := range pkgs {
			for _, impDir := range pkg.ImportDirs {
				if err := discover(impDir); err != nil {
					fmt.Fprintf(os.Stderr, "go-borrow: load author schema in %q: %v\n", impDir, err)
					os.Exit(2)
				}
			}
		}
		for _, pkg := range pkgs {
			if err := discover(pkg.Dir); err != nil {
				fmt.Fprintf(os.Stderr, "go-borrow: load package schema in %q: %v\n", pkg.Dir, err)
				os.Exit(2)
			}
		}
		// Consumer workspace schemas (including nested files under .borrow/).
		if err := discover(absWorkDir); err != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: load workspace schema in %q: %v\n", absWorkDir, err)
			os.Exit(2)
		}
		if err := reg.DiscoverDirRecursive(filepath.Join(absWorkDir, ".borrow")); err != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: load .borrow schema dir: %v\n", err)
			os.Exit(2)
		}
	}

	for _, sp := range schemaPaths {
		info, statErr := os.Stat(sp)
		if statErr != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: stat schema %q: %v\n", sp, statErr)
			os.Exit(2)
		}
		if info.IsDir() {
			if err := reg.LoadDirRecursive(sp); err != nil {
				fmt.Fprintf(os.Stderr, "go-borrow: load schema dir %q: %v\n", sp, err)
				os.Exit(2)
			}
		} else {
			if err := reg.LoadFile(sp); err != nil {
				fmt.Fprintf(os.Stderr, "go-borrow: load schema file %q: %v\n", sp, err)
				os.Exit(2)
			}
		}
	}

	opts := borrowck.Options{
		StrictDrops: strictDrops,
	}

	var allJSON []jsonDiag
	errorCount := 0

	for _, pkg := range pkgs {
		fns := ir.BuildPackage(pkg.Fset, pkg.Files, pkg.Info, reg)
		for _, fn := range fns {
			if dumpIR {
				fmt.Fprint(os.Stdout, ir.FormatFunction(fn))
			}
			diags := borrowck.CheckFunction(fn, opts)
			for _, d := range diags {
				if d.Severity == "" || d.Severity == "error" {
					errorCount++
				}
				if jsonOut {
					allJSON = append(allJSON, toJSONDiag(pkg.ImportPath, pkg.Fset, d))
				} else {
					fmt.Fprintln(os.Stderr, d.Format(pkg.Fset))
				}
			}
		}
	}

	if jsonOut {
		if allJSON == nil {
			allJSON = []jsonDiag{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(allJSON)
	}

	if errorCount > 0 {
		os.Exit(1)
	}
}

func toJSONDiag(pkgPath string, fset *token.FileSet, d borrowck.Diagnostic) jsonDiag {
	sev := d.Severity
	if sev == "" {
		sev = "error"
	}
	jd := jsonDiag{
		Package:  pkgPath,
		Function: d.FuncName,
		Code:     d.Code,
		Severity: sev,
		Position: fmtPos(fset, d.Pos),
		Message:  d.Message,
	}
	for _, n := range d.Notes {
		jd.Notes = append(jd.Notes, jsonNote{
			Position: fmtPos(fset, n.Pos),
			Message:  n.Message,
		})
	}
	return jd
}

func fmtPos(fset *token.FileSet, pos token.Pos) string {
	if fset == nil || !pos.IsValid() {
		return ""
	}
	p := fset.Position(pos)
	if !p.IsValid() {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", p.Filename, p.Line, p.Column)
}
