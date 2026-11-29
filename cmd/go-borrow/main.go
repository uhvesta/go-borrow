package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"github.com/uhvesta/go-borrow/analyzer"
	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/ir"
	"github.com/uhvesta/go-borrow/loader"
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
		schemaPaths    stringList
		strictDrops    bool
		dumpIR         bool
		jsonOut        bool
		noAuto         bool
		checkSchema    bool
		schemaCoverage bool
		workDir        string
		manifestPath   string
		stampPath      string
	)

	flag.Var(&schemaPaths, "schema", "path to a .borrow.toml/.borrow.yaml file or directory (repeatable)")
	flag.BoolVar(&strictDrops, "strict-drops", false, "report E008 errors when must_drop resources exit scope without being dropped")
	flag.BoolVar(&dumpIR, "dump-ir", false, "print the lowered CFG IR for each analyzed function")
	flag.BoolVar(&jsonOut, "json", false, "emit diagnostics as JSON")
	flag.BoolVar(&noAuto, "no-auto-schema", false, "disable automatic discovery of consumer workspace schemas (producer contracts still load)")
	flag.BoolVar(&checkSchema, "check-schema", false, "validate registered schemas against installed package types, functions, and methods")
	flag.BoolVar(&schemaCoverage, "schema-coverage", false, "report per-symbol external schema coverage (declared contract vs inferred fallback)")
	flag.StringVar(&workDir, "dir", ".", "working directory for resolving Go packages and workspace schemas")
	flag.StringVar(&manifestPath, "manifest", "", "path to a JSON package manifest for hermetic analysis without `go list`")
	flag.StringVar(&stampPath, "stamp", "", "optional output stamp file written on success (overrides manifest stamp_file)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: go-borrow [flags] [packages...]\n\n")
		fmt.Fprintf(os.Stderr, "Static borrow checker for Go using generic ownership types and retroactive\n")
		fmt.Fprintf(os.Stderr, "TOML/YAML ownership schemas for stdlib and third-party libraries.\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	var results []analyzer.PackageResult
	var err error
	effectiveStamp := stampPath

	if manifestPath != "" {
		lp, m, loadErr := loader.LoadManifest(manifestPath)
		if loadErr != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: %v\n", loadErr)
			os.Exit(2)
		}
		if effectiveStamp == "" && m != nil {
			effectiveStamp = m.StampFile
		}
		var authorSets []analyzer.AuthorSchemaSet
		var pkgSchemas []analyzer.PackageSchemaSet
		var consumerSchemas []string
		var extraSchemas []string
		manifestStrictDrops := false
		if m != nil {
			for _, s := range m.AuthorSchemaSets {
				authorSets = append(authorSets, analyzer.AuthorSchemaSet{
					Module: s.Module,
					Files:  s.Files,
				})
			}
			for _, ps := range m.PackageSchemas {
				pkgSchemas = append(pkgSchemas, analyzer.PackageSchemaSet{
					ImportPath: ps.ImportPath,
					Files:      ps.Files,
				})
			}
			consumerSchemas = append(consumerSchemas, m.ConsumerSchemas...)
			extraSchemas = append(extraSchemas, m.ExtraSchemas...)
			manifestStrictDrops = m.StrictDrops
		}
		consumerSchemas = append(consumerSchemas, schemaPaths...)

		cfg := analyzer.Config{
			StrictDrops:       strictDrops || manifestStrictDrops,
			SchemaPaths:       consumerSchemas,
			ExtraSchemaPaths:  extraSchemas,
			AuthorSchemaSets:  authorSets,
			PackageSchemaSets: pkgSchemas,
			NoAutoSchema:      true,
			DumpIR:            dumpIR,
		}
		var pkgs []*loader.LoadedPackage
		if lp != nil {
			pkgs = []*loader.LoadedPackage{lp}
		}
		results, err = analyzer.CheckLoaded(pkgs, cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: %v\n", err)
			os.Exit(2)
		}
	} else {
		patterns := flag.Args()
		if len(patterns) == 0 {
			patterns = []string{"."}
		}

		absWorkDir, absErr := filepath.Abs(workDir)
		if absErr != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: resolve dir %q: %v\n", workDir, absErr)
			os.Exit(2)
		}

		cfg := analyzer.Config{
			StrictDrops:  strictDrops,
			SchemaPaths:  schemaPaths,
			NoAutoSchema: noAuto,
			DumpIR:       dumpIR,
		}
		if schemaCoverage {
			rep, covErr := analyzer.AnalyzeSchemaCoverage(absWorkDir, patterns, cfg)
			if covErr != nil {
				fmt.Fprintf(os.Stderr, "go-borrow: %v\n", covErr)
				os.Exit(2)
			}
			if jsonOut {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(rep)
			} else {
				fmt.Fprint(os.Stdout, rep.Format())
			}
			return
		}
		if checkSchema {
			results, err = analyzer.CheckSchemas(absWorkDir, patterns, cfg)
		} else {
			results, err = analyzer.CheckPackages(absWorkDir, patterns, cfg)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: %v\n", err)
			os.Exit(2)
		}
	}

	var allJSON []jsonDiag
	errorCount := 0

	for _, res := range results {
		if dumpIR {
			for _, fn := range res.Functions {
				fmt.Fprint(os.Stdout, ir.FormatFunction(fn))
			}
		}
		for _, d := range res.Diagnostics {
			if d.Severity == "" || d.Severity == "error" {
				errorCount++
			}
			if jsonOut {
				allJSON = append(allJSON, toJSONDiag(res.ImportPath, res.Fset, d))
			} else {
				fmt.Fprintln(os.Stderr, d.FormatRust(res.Fset))
				fmt.Fprintln(os.Stderr)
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

	if effectiveStamp != "" {
		if dir := filepath.Dir(effectiveStamp); dir != "" && dir != "." {
			if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
				fmt.Fprintf(os.Stderr, "go-borrow: create stamp dir %q: %v\n", dir, mkErr)
				os.Exit(2)
			}
		}
		if writeErr := os.WriteFile(effectiveStamp, []byte("ok\n"), 0o644); writeErr != nil {
			fmt.Fprintf(os.Stderr, "go-borrow: write stamp %q: %v\n", effectiveStamp, writeErr)
			os.Exit(2)
		}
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
