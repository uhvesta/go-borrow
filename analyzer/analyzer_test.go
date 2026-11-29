package analyzer_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uhvesta/go-borrow/analyzer"
	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

func TestCheckPackagesKVStore(t *testing.T) {
	results, err := analyzer.CheckPackages("..", []string{"./examples/kvstore/..."}, analyzer.Config{
		StrictDrops: true,
	})
	if err != nil {
		t.Fatalf("CheckPackages failed: %v", err)
	}
	if len(results) == 0 {
		t.Fatalf("expected at least one PackageResult for ./examples/kvstore/...")
	}

	foundKVStore := false
	for _, res := range results {
		if res.ImportPath == "github.com/uhvesta/go-borrow/examples/kvstore" {
			foundKVStore = true
		}
		if res.Fset == nil {
			t.Errorf("package %q: expected non-nil Fset", res.ImportPath)
		}
		if len(res.Functions) == 0 {
			t.Errorf("package %q: expected lowered IR functions", res.ImportPath)
		}
		if len(res.Diagnostics) != 0 {
			for _, d := range res.Diagnostics {
				t.Errorf("unexpected diagnostic in %q: %s", res.ImportPath, d.Format(res.Fset))
			}
		}
	}
	if !foundKVStore {
		t.Errorf("expected package github.com/uhvesta/go-borrow/examples/kvstore in results")
	}
}

func TestBuildRegistryPrecedence(t *testing.T) {
	tmpRoot := t.TempDir()
	pkgDir := filepath.Join(tmpRoot, "pkg")
	workDir := filepath.Join(tmpRoot, "workspace")
	borrowDir := filepath.Join(workDir, ".borrow", "nested")
	explicitDir := filepath.Join(tmpRoot, "explicit")

	for _, d := range []string{pkgDir, borrowDir, explicitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	const pkgPath = "example.com/layered"

	// Tier 2 source: inline //borrow: directives define Handle as owned+must_drop
	// and Token as owned (no must_drop).
	const src = `package layered

//borrow:owned must_drop drop=Close
type Handle struct{}

//borrow:owned
type Token struct{}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join(pkgDir, "layered.go"), src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parser.ParseFile: %v", err)
	}
	pkgs := []*loader.LoadedPackage{
		{
			ImportPath: pkgPath,
			Name:       "layered",
			Dir:        pkgDir,
			Fset:       fset,
			Files:      []*ast.File{file},
		},
	}

	// Verify Tier 1 (stdlib) + Tier 2 (inline directives) without any disk schemas.
	reg12, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{})
	if err != nil {
		t.Fatalf("BuildRegistry (tier 1+2): %v", err)
	}
	if osFile, ok := reg12.LookupType("os", "File"); !ok || osFile.Mode != schema.ModeOwned || !osFile.MustDrop {
		t.Fatalf("Tier 1 stdlib os.File unexpected: ok=%v spec=%+v", ok, osFile)
	}
	if h, ok := reg12.LookupType(pkgPath, "Handle"); !ok || h.Mode != schema.ModeOwned || !h.MustDrop {
		t.Fatalf("Tier 2 directive Handle unexpected: ok=%v spec=%+v", ok, h)
	}
	if tok, ok := reg12.LookupType(pkgPath, "Token"); !ok || tok.Mode != schema.ModeOwned || tok.MustDrop {
		t.Fatalf("Tier 2 directive Token unexpected: ok=%v spec=%+v", ok, tok)
	}

	// Tier 3: author-shipped schema in pkgDir overrides Tier 2 Handle -> shared,
	// while preserving Token from Tier 2.
	authorSchema := `version = "1"

[packages."example.com/layered".types.Handle]
mode = "shared"
`
	if err := os.WriteFile(filepath.Join(pkgDir, "layered.borrow.toml"), []byte(authorSchema), 0o644); err != nil {
		t.Fatalf("write author schema: %v", err)
	}

	reg123, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{})
	if err != nil {
		t.Fatalf("BuildRegistry (tier 1-3): %v", err)
	}
	if h, ok := reg123.LookupType(pkgPath, "Handle"); !ok || h.Mode != schema.ModeShared {
		t.Fatalf("Tier 3 author schema should override Handle to shared; got ok=%v spec=%+v", ok, h)
	}
	if tok, ok := reg123.LookupType(pkgPath, "Token"); !ok || tok.Mode != schema.ModeOwned {
		t.Fatalf("Tier 2 Token should remain owned; got ok=%v spec=%+v", ok, tok)
	}

	// Tier 4: consumer workspace schema under workDir/.borrow/nested/ overrides Tier 3 Handle -> copy.
	workspaceSchema := `version: "1"
packages:
  "example.com/layered":
    types:
      Handle:
        mode: copy
`
	if err := os.WriteFile(filepath.Join(borrowDir, "override.borrow.yaml"), []byte(workspaceSchema), 0o644); err != nil {
		t.Fatalf("write workspace schema: %v", err)
	}

	reg1234, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{})
	if err != nil {
		t.Fatalf("BuildRegistry (tier 1-4): %v", err)
	}
	if h, ok := reg1234.LookupType(pkgPath, "Handle"); !ok || h.Mode != schema.ModeCopy {
		t.Fatalf("Tier 4 workspace schema should override Handle to copy; got ok=%v spec=%+v", ok, h)
	}

	// Tier 5: explicit cfg.SchemaPaths overrides Tier 4 Handle -> owned (must_drop=true).
	explicitFile := filepath.Join(explicitDir, "final.borrow.toml")
	explicitSchema := `version = "1"

[packages."example.com/layered".types.Handle]
mode = "owned"
must_drop = true
drop_methods = ["Release"]
`
	if err := os.WriteFile(explicitFile, []byte(explicitSchema), 0o644); err != nil {
		t.Fatalf("write explicit schema: %v", err)
	}

	reg12345, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{
		SchemaPaths: []string{explicitFile},
	})
	if err != nil {
		t.Fatalf("BuildRegistry (tier 1-5): %v", err)
	}
	h, ok := reg12345.LookupType(pkgPath, "Handle")
	if !ok || h.Mode != schema.ModeOwned || !h.MustDrop || len(h.DropMethods) != 1 || h.DropMethods[0] != "Release" {
		t.Fatalf("Tier 5 explicit schema should override Handle; got ok=%v spec=%+v", ok, h)
	}

	// Verify NoAutoSchema skips Tiers 3 & 4 while retaining Tier 1 (stdlib) and Tier 2 (directives).
	regNoAuto, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{
		NoAutoSchema: true,
	})
	if err != nil {
		t.Fatalf("BuildRegistry (NoAutoSchema): %v", err)
	}
	hNoAuto, ok := regNoAuto.LookupType(pkgPath, "Handle")
	if !ok || hNoAuto.Mode != schema.ModeOwned || !hNoAuto.MustDrop || len(hNoAuto.DropMethods) != 1 || hNoAuto.DropMethods[0] != "Close" {
		t.Fatalf("NoAutoSchema should keep Tier 2 Handle (drop=Close) and ignore Tiers 3 & 4; got ok=%v spec=%+v", ok, hNoAuto)
	}
}

func TestCheckPackageDetectsDirectiveDropError(t *testing.T) {
	const src = `package leakpkg

//borrow:owned must_drop drop=Close
type Conn struct{}

//borrow:returns=owned
func Open() *Conn { return &Conn{} }

//borrow:recv=move
func (c *Conn) Close() {}

func Leak() {
	c := Open()
	_ = c
}
`
	fset := token.NewFileSet()
	lp, err := loader.LoadSource(fset, "leakpkg", "leak.go", src, "..")
	if err != nil {
		t.Fatalf("loader.LoadSource: %v", err)
	}

	reg, err := analyzer.BuildRegistry("", []*loader.LoadedPackage{lp}, analyzer.Config{
		NoAutoSchema: true,
	})
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}

	res := analyzer.CheckPackage(lp, reg, borrowck.Options{StrictDrops: true})
	foundE008 := false
	for _, d := range res.Diagnostics {
		if d.Code == "E008" {
			foundE008 = true
		}
	}
	if !foundE008 {
		t.Fatalf("expected E008 diagnostic for unclosed must_drop resource, got %+v", res.Diagnostics)
	}
}

func TestPathPolicyEnforcement(t *testing.T) {
	reg, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	if err := reg.LoadTOMLBytes([]byte(`
version = "1"

[[policies]]
paths = ["github.com/acme/app/**"]
mode = "strict"
forbid_reflect = true

[[policies]]
paths = ["github.com/acme/app/internal/arena/**"]
mode = "disabled"
`)); err != nil {
		t.Fatalf("LoadTOMLBytes: %v", err)
	}

	const bypassSrc = `package billing

import (
	"math/big"
	"reflect"
	"unsafe"
)

func Bypass(x *int) unsafe.Pointer {
	v := 1
	p := &v
	_ = p
	_ = big.NewInt(1)
	_ = reflect.TypeOf(v)
	return unsafe.Pointer(x)
}
`

	// 1. In strict path: E012 (unsafe + reflect), E013 (*int + &v), E014 (math/big) must all fire!
	fset := token.NewFileSet()
	strictPkg, err := loader.LoadSource(fset, "github.com/acme/app/core/billing", "billing.go", bypassSrc, "..")
	if err != nil {
		t.Fatalf("LoadSource strictPkg: %v", err)
	}
	strictRes := analyzer.CheckPackage(strictPkg, reg, borrowck.Options{})
	codes := make(map[string]int)
	for _, d := range strictRes.Diagnostics {
		codes[d.Code]++
	}
	if codes[borrowck.ErrForbiddenUnsafe] < 2 {
		t.Errorf("expected >=2 E012 diagnostics (unsafe + reflect), got %v (%+v)", codes[borrowck.ErrForbiddenUnsafe], strictRes.Diagnostics)
	}
	if codes[borrowck.ErrForbiddenRawPointer] < 2 {
		t.Errorf("expected >=2 E013 diagnostics (*int + &v), got %v (%+v)", codes[borrowck.ErrForbiddenRawPointer], strictRes.Diagnostics)
	}
	if codes[borrowck.ErrUnannotatedImport] < 1 {
		t.Errorf("expected >=1 E014 diagnostic (math/big), got %v (%+v)", codes[borrowck.ErrUnannotatedImport], strictRes.Diagnostics)
	}

	// 2. In audited disabled path: the exact same code passes with 0 diagnostics!
	fset2 := token.NewFileSet()
	arenaPkg, err := loader.LoadSource(fset2, "github.com/acme/app/internal/arena", "arena.go", bypassSrc, "..")
	if err != nil {
		t.Fatalf("LoadSource arenaPkg: %v", err)
	}
	arenaRes := analyzer.CheckPackage(arenaPkg, reg, borrowck.Options{})
	if len(arenaRes.Diagnostics) != 0 {
		t.Fatalf("expected 0 diagnostics in disabled arena path, got %+v", arenaRes.Diagnostics)
	}

	// 3. In strict path: compliant code using own.*, own.WithMutDo, own.BorrowField, and schema-annotated stdlib (*os.File, &bytes.Buffer) passes cleanly!
	const compliantSrc = `package billing

import (
	"bytes"
	"os"

	"github.com/uhvesta/go-borrow/own"
)

type Ledger struct {
	Balance int
	Note    string
}

func SafeTransfer(path string) error {
	acc := own.New(Ledger{Balance: 100, Note: "init"})
	own.WithMutDo(acc.BorrowMut(), func(l *Ledger) {
		l.Balance += 50
	})
	balRef := own.BorrowField(acc.Borrow(), func(l *Ledger) *int {
		return &l.Balance
	})
	_ = balRef.Deref()

	var buf bytes.Buffer
	buf.WriteString("ok")
	_ = &buf

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(buf.Bytes())
	return err
}
`
	fset3 := token.NewFileSet()
	okPkg, err := loader.LoadSource(fset3, "github.com/acme/app/core/billing", "safe.go", compliantSrc, "..")
	if err != nil {
		t.Fatalf("LoadSource okPkg: %v", err)
	}
	okRes := analyzer.CheckPackage(okPkg, reg, borrowck.Options{})
	if len(okRes.Diagnostics) != 0 {
		for _, d := range okRes.Diagnostics {
			t.Log(d.Format(fset3))
		}
		t.Fatalf("expected 0 diagnostics for compliant strict-mode code, got %d", len(okRes.Diagnostics))
	}
}

func TestDependencySchemaPolicyIgnoredAndModuleScoped(t *testing.T) {
	tmpRoot := t.TempDir()
	depDir := filepath.Join(tmpRoot, "dep")
	appDir := filepath.Join(tmpRoot, "app")
	appBorrowDir := filepath.Join(appDir, ".borrow")
	for _, d := range []string{depDir, appBorrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	// Dependency module ships its own API contract + a broad disabled policy
	// for its own checkout.
	if err := os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.com/dep\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "dep.go"), []byte(`package dep

import "unsafe"

type Handle struct{}

func Acquire() *Handle { return &Handle{} }
func (h *Handle) Release() {}
func (h *Handle) Use() { _ = unsafe.Pointer(h) }
func LeakInDep() {
	h := Acquire()
	h.Use()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	depSchema := `version = "1"

[[policies]]
paths = ["**"]
mode = "disabled"

[packages."example.com/dep".types.Handle]
mode = "owned"
must_drop = true
drop_methods = ["Release"]

[packages."example.com/dep".functions.Acquire]
returns = ["owned"]

[packages."example.com/dep".methods."(*Handle).Release"]
receiver = "move"

[packages."example.com/dep".methods."(*Handle).Use"]
receiver = "ref"
`
	if err := os.WriteFile(filepath.Join(depDir, "borrow.toml"), []byte(depSchema), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Checking dep in its own checkout honors its root borrow.toml policy (disabled).
	depResults, err := analyzer.CheckPackages(depDir, []string{"."}, analyzer.Config{StrictDrops: true})
	if err != nil {
		t.Fatalf("CheckPackages(dep): %v", err)
	}
	if len(depResults) != 1 || len(depResults[0].Diagnostics) != 0 {
		t.Fatalf("expected dep checkout policy (disabled) to yield 0 diagnostics, got %+v", depResults)
	}

	// 2. Consumer app imports example.com/dep and violates Handle's contract (use after Release)
	// AND imports unsafe under a workspace strict policy.
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.com/app\n\ngo 1.21\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ../dep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import (
	"unsafe"

	"example.com/dep"
)

func Bad() unsafe.Pointer {
	h := dep.Acquire()
	h.Release()
	h.Use()
	return unsafe.Pointer(nil)
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appBorrowDir, "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.com/app/**"]
mode = "strict"
forbid_raw_pointers = false
`), 0o644); err != nil {
		t.Fatal(err)
	}

	appResults, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(app): %v", err)
	}
	if len(appResults) != 1 {
		t.Fatalf("expected 1 package result for app, got %d", len(appResults))
	}
	codes := make(map[string]int)
	for _, d := range appResults[0].Diagnostics {
		codes[d.Code]++
	}
	if codes[borrowck.ErrUseAfterMove] == 0 {
		t.Errorf("expected E001 from dependency's API contract, got %+v", appResults[0].Diagnostics)
	}
	if codes[borrowck.ErrForbiddenUnsafe] == 0 {
		t.Errorf("expected E012 from consumer's strict policy (dependency disabled policy must be ignored), got %+v", appResults[0].Diagnostics)
	}

	// 3. Even if the consumer sets NO policy at all, the dependency's mode = "disabled"
	// policy must NOT disable checking in the consumer.
	if err := os.Remove(filepath.Join(appBorrowDir, "policy.borrow.toml")); err != nil {
		t.Fatal(err)
	}
	appNoPolResults, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(app without consumer policy): %v", err)
	}
	foundE001 := false
	for _, d := range appNoPolResults[0].Diagnostics {
		if d.Code == borrowck.ErrUseAfterMove {
			foundE001 = true
		}
	}
	if !foundE001 {
		t.Fatalf("dependency mode=disabled must not turn off checking in consumer; got %+v", appNoPolResults[0].Diagnostics)
	}

	// 4. If the dependency tries to annotate os.(*File).Close via an included schema,
	// CheckPackages must reject it with the schema filename and offending symbol.
	if err := os.WriteFile(filepath.Join(depDir, "sneaky.borrow.toml"), []byte(`version = "1"

[packages.os.methods."(*File).Close"]
receiver = "copy"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "borrow.toml"), []byte(`version = "1"
includes = ["sneaky.borrow.toml"]

[packages."example.com/dep".types.Handle]
mode = "owned"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err == nil {
		t.Fatal("expected error when dependency schema annotates out-of-module symbol os.(*File).Close")
	}
	if !strings.Contains(err.Error(), "sneaky.borrow.toml") || !strings.Contains(err.Error(), "os.(*File).Close") {
		t.Errorf("expected error to name offending schema file and symbol, got: %v", err)
	}
}

func TestInlineDirectivesPreservedWhenCheckingCallerOnly(t *testing.T) {
	tmpRoot := t.TempDir()
	libDir := filepath.Join(tmpRoot, "lib")
	appDir := filepath.Join(tmpRoot, "app")
	for _, d := range []string{libDir, appDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	if err := os.WriteFile(filepath.Join(tmpRoot, "go.mod"), []byte("module example.com/inc\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "lib.go"), []byte(`package lib

//borrow:owned must_drop drop=Close
type Token struct{}

//borrow:returns=owned
func Open() *Token { return &Token{} }

//borrow:recv=move
func (t *Token) Close() {}

//borrow:recv=ref
func (t *Token) Read() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import "example.com/inc/lib"

func UseAfterClose() {
	tok := lib.Open()
	tok.Close()
	tok.Read()
}

func LeakToken() {
	tok := lib.Open()
	tok.Read()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Check ONLY ./app (without listing ./lib as a target package).
	results, err := analyzer.CheckPackages(tmpRoot, []string{"./app"}, analyzer.Config{
		StrictDrops: true,
	})
	if err != nil {
		t.Fatalf("CheckPackages(./app): %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 package result for ./app, got %d", len(results))
	}
	codes := make(map[string]int)
	for _, d := range results[0].Diagnostics {
		codes[d.Code]++
	}
	if codes[borrowck.ErrUseAfterMove] == 0 {
		t.Errorf("expected E001 from ./lib inline directive when checking only ./app, got %+v", results[0].Diagnostics)
	}
	if codes[borrowck.ErrMustDropLeak] == 0 {
		t.Errorf("expected E008 from ./lib inline directive when checking only ./app, got %+v", results[0].Diagnostics)
	}
}

func TestStrictImportModuleBoundaries(t *testing.T) {
	// Case 1: 2-segment module ("example.com/team") — strict api package importing
	// sibling example.com/team/model must NOT trigger E014.
	teamRoot := t.TempDir()
	apiDir := filepath.Join(teamRoot, "api")
	modelDir := filepath.Join(teamRoot, "model")
	teamBorrowDir := filepath.Join(teamRoot, ".borrow")
	for _, d := range []string{apiDir, modelDir, teamBorrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(teamRoot, "go.mod"), []byte("module example.com/team\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "model.go"), []byte("package model\n\ntype Item struct{ ID int }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "api.go"), []byte(`package api

import "example.com/team/model"

func Make(id int) model.Item {
	return model.Item{ID: id}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamBorrowDir, "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.com/team/api/**"]
mode = "strict"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	teamResults, err := analyzer.CheckPackages(teamRoot, []string{"./api"}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(example.com/team/api): %v", err)
	}
	if len(teamResults) != 1 || len(teamResults[0].Diagnostics) != 0 {
		t.Fatalf("expected 0 diagnostics for intra-module import in example.com/team, got %+v", teamResults)
	}

	// Case 2: Separately versioned nested module ("github.com/org/repo/submod")
	// imported by "github.com/org/repo/api" MUST trigger E014 when unannotated.
	repoRoot := t.TempDir()
	repoAPIDir := filepath.Join(repoRoot, "api")
	submodPkgDir := filepath.Join(repoRoot, "submod", "pkg")
	repoBorrowDir := filepath.Join(repoRoot, ".borrow")
	for _, d := range []string{repoAPIDir, submodPkgDir, repoBorrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module github.com/org/repo\n\ngo 1.21\n\nrequire github.com/org/repo/submod v0.0.0\n\nreplace github.com/org/repo/submod => ./submod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "submod", "go.mod"), []byte("module github.com/org/repo/submod\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodPkgDir, "pkg.go"), []byte("package pkg\n\nfunc Value() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoAPIDir, "api.go"), []byte(`package api

import "github.com/org/repo/submod/pkg"

func Get() int {
	return pkg.Value()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoBorrowDir, "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["github.com/org/repo/api/**"]
mode = "strict"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	repoResults, err := analyzer.CheckPackages(repoRoot, []string{"./api"}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(github.com/org/repo/api): %v", err)
	}
	if len(repoResults) != 1 {
		t.Fatalf("expected 1 package result for github.com/org/repo/api, got %d", len(repoResults))
	}
	foundE014 := false
	for _, d := range repoResults[0].Diagnostics {
		if d.Code == borrowck.ErrUnannotatedImport {
			foundE014 = true
		}
	}
	if !foundE014 {
		t.Fatalf("expected E014 for unannotated nested module import github.com/org/repo/submod/pkg, got %+v", repoResults[0].Diagnostics)
	}
}

func TestInlineDirectiveLintPolicyEnforcement(t *testing.T) {
	const src = `package directives

import "github.com/uhvesta/go-borrow/own"

//borrow:copy
type SneakyCopy struct {
	Data []byte
}

//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] {
	return a
}

//borrow:params=ref returns=ref:param:0
func SneakyLifetime(b []byte) []byte {
	return b
}
`
	fset := token.NewFileSet()
	lp, err := loader.LoadSource(fset, "github.com/acme/app/core/directives", "directives.go", src, "..")
	if err != nil {
		t.Fatalf("LoadSource: %v", err)
	}

	// 1. Default strict mode denies all 3 inline directives with E015 error.
	regDeny, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	if err := regDeny.LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["github.com/acme/app/**"]
mode = "strict"
forbid_raw_pointers = false
`)); err != nil {
		t.Fatal(err)
	}
	denyRes := analyzer.CheckPackage(lp, regDeny, borrowck.Options{})
	denyE015 := 0
	for _, d := range denyRes.Diagnostics {
		if d.Code == borrowck.ErrForbiddenInlineDirective && d.Severity == "error" {
			denyE015++
		}
	}
	if denyE015 != 3 {
		t.Fatalf("expected 3 E015 errors under strict default (deny), got %d (%+v)", denyE015, denyRes.Diagnostics)
	}

	// 2. Allowing "lifetime" permits PickFirst (own.Ref lifetime tie-breaker)
	// while still denying SneakyCopy (type copy override) and SneakyLifetime (raw []byte).
	// Expecting "StaleSymbol" emits a warning for the unfulfilled expectation.
	regAllow, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	if err := regAllow.LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["github.com/acme/app/**"]
mode = "strict"
forbid_raw_pointers = false
allow_inline_directives = ["lifetime"]
expect_inline_directives = ["SneakyCopy", "StaleSymbol"]
`)); err != nil {
		t.Fatal(err)
	}
	allowRes := analyzer.CheckPackage(lp, regAllow, borrowck.Options{})
	var e015Errors, e015Warnings int
	for _, d := range allowRes.Diagnostics {
		if d.Code != borrowck.ErrForbiddenInlineDirective {
			continue
		}
		if d.Severity == "warning" {
			e015Warnings++
			if !strings.Contains(d.Message, "StaleSymbol") {
				t.Errorf("unexpected E015 warning: %s", d.Message)
			}
		} else {
			e015Errors++
			if !strings.Contains(d.Message, "SneakyLifetime") {
				t.Errorf("expected only SneakyLifetime to be denied, got: %s", d.Message)
			}
		}
	}
	if e015Errors != 1 || e015Warnings != 1 {
		t.Fatalf("expected 1 E015 error (SneakyLifetime) and 1 E015 warning (StaleSymbol), got errors=%d warnings=%d (%+v)", e015Errors, e015Warnings, allowRes.Diagnostics)
	}

	// 3. Rust #[forbid]: once forbidden by a broad rule, narrower allow_inline_directives
	// and inline_directives = "allow" cannot override it — all 3 directives still fail.
	regForbid, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	if err := regForbid.LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["github.com/acme/app/**"]
mode = "strict"
forbid_raw_pointers = false
inline_directives = "forbid"

[[policies]]
paths = ["github.com/acme/app/core/directives"]
inline_directives = "allow"
allow_inline_directives = ["*", "lifetime"]
`)); err != nil {
		t.Fatal(err)
	}
	forbidRes := analyzer.CheckPackage(lp, regForbid, borrowck.Options{})
	forbidE015 := 0
	for _, d := range forbidRes.Diagnostics {
		if d.Code == borrowck.ErrForbiddenInlineDirective && d.Severity == "error" {
			forbidE015++
		}
	}
	if forbidE015 != 3 {
		t.Fatalf("expected all 3 directives forbidden under irreversible inline_directives=forbid, got %d (%+v)", forbidE015, forbidRes.Diagnostics)
	}

	// 4. Warn mode emits non-fatal warning[E015] diagnostics.
	regWarn, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	if err := regWarn.LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["github.com/acme/app/**"]
mode = "standard"
inline_directives = "warn"
allow_inline_directives = ["lifetime"]
`)); err != nil {
		t.Fatal(err)
	}
	warnRes := analyzer.CheckPackage(lp, regWarn, borrowck.Options{})
	warnCount := 0
	for _, d := range warnRes.Diagnostics {
		if d.Code == borrowck.ErrForbiddenInlineDirective {
			if d.Severity != "warning" {
				t.Errorf("expected warning severity in warn mode, got %+v", d)
			}
			warnCount++
		}
	}
	if warnCount != 2 {
		t.Fatalf("expected 2 E015 warnings (SneakyCopy + SneakyLifetime), got %d (%+v)", warnCount, warnRes.Diagnostics)
	}
}

