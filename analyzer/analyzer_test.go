package analyzer_test

import (
	"fmt"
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

	// Tier 4: consumer workspace schema under workDir/.borrow/nested/ CANNOT override
	// producer-defined Handle — must fail with a configuration error pointing to both files.
	badOverridePath := filepath.Join(borrowDir, "bad_override.borrow.yaml")
	badWorkspaceSchema := `version: "1"
packages:
  "example.com/layered":
    types:
      Handle:
        mode: copy
`
	if err := os.WriteFile(badOverridePath, []byte(badWorkspaceSchema), 0o644); err != nil {
		t.Fatalf("write bad workspace override: %v", err)
	}
	if _, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{}); err == nil {
		t.Fatal("expected error when Tier 4 workspace schema overrides producer-defined Handle")
	} else if !strings.Contains(err.Error(), "bad_override.borrow.yaml") || !strings.Contains(err.Error(), "layered.borrow.toml") {
		t.Errorf("expected error to point to both consumer and producer declarations, got: %v", err)
	}
	if err := os.Remove(badOverridePath); err != nil {
		t.Fatal(err)
	}

	// Tier 4: consumer workspace schema CAN annotate unannotated symbols in the same
	// package (Extra) and unannotated third-party packages.
	workspaceSchema := `version: "1"
packages:
  "example.com/layered":
    types:
      Extra:
        mode: copy
  "example.com/thirdparty":
    types:
      Client:
        mode: owned
`
	if err := os.WriteFile(filepath.Join(borrowDir, "consumer.borrow.yaml"), []byte(workspaceSchema), 0o644); err != nil {
		t.Fatalf("write workspace schema: %v", err)
	}

	reg1234, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{})
	if err != nil {
		t.Fatalf("BuildRegistry (tier 1-4): %v", err)
	}
	if h, ok := reg1234.LookupType(pkgPath, "Handle"); !ok || h.Mode != schema.ModeShared {
		t.Fatalf("producer Handle should remain shared; got ok=%v spec=%+v", ok, h)
	}
	if extra, ok := reg1234.LookupType(pkgPath, "Extra"); !ok || extra.Mode != schema.ModeCopy {
		t.Fatalf("Tier 4 workspace schema should annotate unannotated Extra; got ok=%v spec=%+v", ok, extra)
	}
	if client, ok := reg1234.LookupType("example.com/thirdparty", "Client"); !ok || client.Mode != schema.ModeOwned {
		t.Fatalf("Tier 4 workspace schema should annotate thirdparty Client; got ok=%v spec=%+v", ok, client)
	}

	// Tier 5: explicit cfg.SchemaPaths CAN override Tier 4 consumer-authored Extra,
	// while still refusing to override producer-defined Handle.
	explicitFile := filepath.Join(explicitDir, "final.borrow.toml")
	explicitSchema := `version = "1"

[packages."example.com/layered".types.Extra]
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
	extra, ok := reg12345.LookupType(pkgPath, "Extra")
	if !ok || extra.Mode != schema.ModeOwned || !extra.MustDrop || len(extra.DropMethods) != 1 || extra.DropMethods[0] != "Release" {
		t.Fatalf("Tier 5 explicit schema should override consumer-authored Extra; got ok=%v spec=%+v", ok, extra)
	}

	// Verify NoAutoSchema skips Tier 4 (workspace discovery) while STILL preserving
	// all producer contracts (Tier 1 stdlib, Tier 2 directives, Tier 3 author schemas).
	regNoAuto, err := analyzer.BuildRegistry(workDir, pkgs, analyzer.Config{
		NoAutoSchema: true,
	})
	if err != nil {
		t.Fatalf("BuildRegistry (NoAutoSchema): %v", err)
	}
	if hNoAuto, ok := regNoAuto.LookupType(pkgPath, "Handle"); !ok || hNoAuto.Mode != schema.ModeShared {
		t.Fatalf("NoAutoSchema should preserve Tier 3 producer Handle (shared); got ok=%v spec=%+v", ok, hNoAuto)
	}
	if tokNoAuto, ok := regNoAuto.LookupType(pkgPath, "Token"); !ok || tokNoAuto.Mode != schema.ModeOwned {
		t.Fatalf("NoAutoSchema should preserve Tier 2 producer Token (owned); got ok=%v spec=%+v", ok, tokNoAuto)
	}
	if _, ok := regNoAuto.LookupType("example.com/thirdparty", "Client"); ok {
		t.Fatal("NoAutoSchema should skip Tier 4 workspace schema (example.com/thirdparty.Client)")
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

func TestAddingPackageToCommandPreservesCallerDiagnostics(t *testing.T) {
	tmpRoot := t.TempDir()
	libDir := filepath.Join(tmpRoot, "lib")
	appDir := filepath.Join(tmpRoot, "app")
	for _, d := range []string{libDir, appDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(tmpRoot, "go.mod"), []byte("module example.org/prec\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Producer declares Handle as copy inline, and refines Handle to owned in its
	// own author-shipped lib.borrow.toml (Tier 3 > Tier 2 within the producer).
	if err := os.WriteFile(filepath.Join(libDir, "lib.go"), []byte(`package lib

//borrow:copy
type Handle struct {
	N int
}

func New() Handle { return Handle{N: 1} }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "lib.borrow.toml"), []byte(`version = "1"

[packages."example.org/prec/lib".types.Handle]
mode = "owned"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import "example.org/prec/lib"

func UseAfterMove() int {
	h := lib.New()
	k := h
	_ = k
	return h.N
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	countAppE001 := func(results []analyzer.PackageResult) int {
		n := 0
		for _, res := range results {
			if res.ImportPath != "example.org/prec/app" {
				continue
			}
			for _, d := range res.Diagnostics {
				if d.Code == borrowck.ErrUseAfterMove {
					n++
				}
			}
		}
		return n
	}

	callerOnly, err := analyzer.CheckPackages(tmpRoot, []string{"./app"}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(./app): %v", err)
	}
	if got := countAppE001(callerOnly); got == 0 {
		t.Fatalf("expected E001 when checking ./app alone, got %+v", callerOnly)
	}

	// Adding ./lib BEFORE ./app in the same command must NOT re-apply //borrow:copy
	// over lib.borrow.toml during lowering!
	bothPkgs, err := analyzer.CheckPackages(tmpRoot, []string{"./lib", "./app"}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(./lib ./app): %v", err)
	}
	if got := countAppE001(bothPkgs); got == 0 {
		t.Fatalf("expected E001 in ./app to be preserved when ./lib is checked in the same command, got %+v", bothPkgs)
	}

	// Producer contracts must also be preserved under -no-auto-schema.
	noAuto, err := analyzer.CheckPackages(tmpRoot, []string{"./app"}, analyzer.Config{NoAutoSchema: true})
	if err != nil {
		t.Fatalf("CheckPackages(./app, NoAutoSchema): %v", err)
	}
	if got := countAppE001(noAuto); got == 0 {
		t.Fatalf("expected producer contract to remain enforced under -no-auto-schema, got %+v", noAuto)
	}
}

func TestProducerAuthorityPerSymbolAndConsumerCompletion(t *testing.T) {
	tmpRoot := t.TempDir()
	depDir := filepath.Join(tmpRoot, "dep")
	appDir := filepath.Join(tmpRoot, "app")
	borrowDir := filepath.Join(appDir, ".borrow")
	for _, d := range []string{depDir, appDir, borrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.org/dep\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Producer annotates Conn as owned + must_drop, but leaves Pool.Acquire and Token unannotated.
	if err := os.WriteFile(filepath.Join(depDir, "dep.go"), []byte(`package dep

//borrow:owned must_drop drop=Close
type Conn struct{}

//borrow:recv=move
func (c *Conn) Close() {}

type Pool struct{}

func (p *Pool) Acquire() *Conn { return &Conn{} }

type Token struct{ ID int }

func NewToken() Token { return Token{ID: 1} }
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.org/app\n\ngo 1.21\n\nrequire example.org/dep v0.0.0\n\nreplace example.org/dep => ../dep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import "example.org/dep"

func Bad(p *dep.Pool) int {
	c := p.Acquire()
	_ = c
	tok := dep.NewToken()
	tok2 := tok
	_ = tok2
	return tok.ID
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Producer says Conn is owned; consumer says Conn is copy -> configuration error
	// pointing to BOTH consumer schema file AND producer's inline //borrow: declaration.
	overridePath := filepath.Join(borrowDir, "override.borrow.toml")
	if err := os.WriteFile(overridePath, []byte(`version = "1"

[packages."example.org/dep".types.Conn]
mode = "copy"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err == nil {
		t.Fatal("expected configuration error when consumer overrides producer-defined Conn")
	}
	if !strings.Contains(err.Error(), "override.borrow.toml") || !strings.Contains(err.Error(), "dep.go") {
		t.Errorf("expected error to point to both consumer schema and producer dep.go declaration, got: %v", err)
	}

	// 2. Consumer leaves Conn alone and annotates unannotated Pool.Acquire + Token ->
	// accepted and enforced (E008 on leaked Conn from Acquire, E001 on moved Token).
	if err := os.WriteFile(overridePath, []byte(`version = "1"

[packages."example.org/dep".types.Token]
mode = "owned"

[packages."example.org/dep".methods."(*Pool).Acquire"]
receiver = "ref"
returns = ["owned"]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{StrictDrops: true})
	if err != nil {
		t.Fatalf("CheckPackages with consumer completion failed: %v", err)
	}
	codes := make(map[string]int)
	for _, d := range res[0].Diagnostics {
		codes[d.Code]++
	}
	if codes[borrowck.ErrMustDropLeak] == 0 {
		t.Errorf("expected E008 on leaked Conn returned by consumer-annotated Pool.Acquire, got %+v", res[0].Diagnostics)
	}
	if codes[borrowck.ErrUseAfterMove] == 0 {
		t.Errorf("expected E001 on moved Token annotated by consumer, got %+v", res[0].Diagnostics)
	}
}

func TestStaleSchemaValidationAndRolloutControls(t *testing.T) {
	tmpRoot := t.TempDir()
	libDir := filepath.Join(tmpRoot, "extlib")
	legacyDir := filepath.Join(tmpRoot, "legacy")
	appDir := filepath.Join(tmpRoot, "app")
	borrowDir := filepath.Join(appDir, ".borrow")
	for _, d := range []string{libDir, legacyDir, appDir, borrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// External library exporting Run (NOT Rnu).
	if err := os.WriteFile(filepath.Join(libDir, "go.mod"), []byte("module example.org/extlib\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "extlib.go"), []byte("package extlib\n\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unannotated legacy dependency.
	if err := os.WriteFile(filepath.Join(legacyDir, "go.mod"), []byte("module example.org/legacy\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "legacy.go"), []byte("package legacy\n\nfunc Old() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Consumer app importing both extlib and legacy.
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(`module example.org/app

go 1.21

require (
	example.org/extlib v0.0.0
	example.org/legacy v0.0.0
)

replace (
	example.org/extlib => ../extlib
	example.org/legacy => ../legacy
)
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import (
	"example.org/extlib"
	"example.org/legacy"
)

func Main() {
	extlib.Run()
	legacy.Old()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Typo in schema (`functions.Rnu` instead of `Run`) must trigger E016,
	// while `allow_unannotated_imports = ["example.org/legacy"]` exempts legacy from E014.
	if err := os.WriteFile(filepath.Join(borrowDir, "schemas.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.org/app/**"]
mode = "strict"
allow_unannotated_imports = ["example.org/legacy"]

[packages."example.org/extlib".functions.Rnu]
params = []
`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages: %v", err)
	}
	var foundE016, foundE014 bool
	for _, d := range res[0].Diagnostics {
		if d.Code == borrowck.ErrInvalidSchemaEntry && strings.Contains(d.Message, "Rnu") {
			foundE016 = true
		}
		if d.Code == borrowck.ErrUnannotatedImport {
			foundE014 = true
		}
	}
	if !foundE016 {
		t.Errorf("expected E016 for unresolved schema function Rnu, got %+v", res[0].Diagnostics)
	}
	if foundE014 {
		t.Errorf("expected example.org/legacy to be exempted by allow_unannotated_imports, got %+v", res[0].Diagnostics)
	}

	// CheckSchemas (-check-schema) also reports the unresolved Rnu entry.
	schemaRes, err := analyzer.CheckSchemas(appDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckSchemas: %v", err)
	}
	if len(schemaRes) != 1 || len(schemaRes[0].Diagnostics) != 1 || schemaRes[0].Diagnostics[0].Code != borrowck.ErrInvalidSchemaEntry {
		t.Fatalf("expected 1 E016 diagnostic from CheckSchemas, got %+v", schemaRes)
	}

	// 2. Fix typo to `Run` and test `severity = "warning"` rollout control:
	// all diagnostics (E014 when legacy isn't exempted) are downgraded to warnings.
	if err := os.WriteFile(filepath.Join(borrowDir, "schemas.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.org/app/**"]
mode = "strict"
severity = "warning"

[packages."example.org/extlib".functions.Run]
params = []
`), 0o644); err != nil {
		t.Fatal(err)
	}
	warnRes, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages(severity=warning): %v", err)
	}
	if len(warnRes[0].Diagnostics) == 0 {
		t.Fatalf("expected E014 warning for unexempted example.org/legacy")
	}
	for _, d := range warnRes[0].Diagnostics {
		if d.Severity != "warning" {
			t.Errorf("expected severity=warning under rollout policy, got %+v", d)
		}
	}
}

func TestProducerMethodLockCanonicalizesReceiverSpelling(t *testing.T) {
	tmpRoot := t.TempDir()
	depDir := filepath.Join(tmpRoot, "dep")
	appDir := filepath.Join(tmpRoot, "app")
	borrowDir := filepath.Join(appDir, ".borrow")
	for _, d := range []string{depDir, appDir, borrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.org/dep\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "dep.go"), []byte(`package dep

type Handle struct{}

func (h *Handle) End() {}
func (h *Handle) Use() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Producer declares (*Handle).End as consuming (receiver = "move").
	if err := os.WriteFile(filepath.Join(depDir, "borrow.toml"), []byte(`version = "1"

[packages."example.org/dep".types.Handle]
mode = "owned"

[packages."example.org/dep".methods."(*Handle).End"]
receiver = "move"

[packages."example.org/dep".methods."(*Handle).Use"]
receiver = "ref"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.org/app\n\ngo 1.21\n\nrequire example.org/dep v0.0.0\n\nreplace example.org/dep => ../dep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import "example.org/dep"

func Bad() {
	var h dep.Handle
	h.End()
	h.Use()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Consumer tries to override using value-receiver spelling "(Handle).End".
	if err := os.WriteFile(filepath.Join(borrowDir, "override.borrow.toml"), []byte(`version = "1"

[packages."example.org/dep".methods."(Handle).End"]
receiver = "ref"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := analyzer.CheckPackages(appDir, []string{"."}, analyzer.Config{})
	if err == nil {
		t.Fatal("expected configuration error when consumer overrides producer (*Handle).End via (Handle).End")
	}
	if !strings.Contains(err.Error(), "override.borrow.toml") || !strings.Contains(err.Error(), "borrow.toml") {
		t.Errorf("expected error pointing to both consumer and producer schema files, got: %v", err)
	}
}

func TestInvocationDirectoryPreservesProducerAndWorkspaceEnforcement(t *testing.T) {
	// Part 1: Checking ./producer from parent vs checking . from inside producer
	// with -no-auto-schema must both enforce producer/borrow.toml.
	root1 := t.TempDir()
	prodDir := filepath.Join(root1, "producer")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root1, "go.mod"), []byte("module example.org/mono\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "producer.go"), []byte(`package producer

type Token struct{}

func New() *Token { return &Token{} }
func (t *Token) End() {}
func (t *Token) Use() {}

func Bad() {
	tok := New()
	tok.End()
	tok.Use()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "borrow.toml"), []byte(`version = "1"

[packages."example.org/mono/producer".types.Token]
mode = "owned"

[packages."example.org/mono/producer".functions.New]
returns = ["owned"]

[packages."example.org/mono/producer".methods."(*Token).End"]
receiver = "move"

[packages."example.org/mono/producer".methods."(*Token).Use"]
receiver = "ref"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	hasE001 := func(results []analyzer.PackageResult) bool {
		for _, r := range results {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrUseAfterMove {
					return true
				}
			}
		}
		return false
	}

	fromParent, err := analyzer.CheckPackages(root1, []string{"./producer"}, analyzer.Config{NoAutoSchema: true})
	if err != nil {
		t.Fatalf("CheckPackages from parent: %v", err)
	}
	if !hasE001(fromParent) {
		t.Fatalf("expected E001 checking ./producer from parent with -no-auto-schema, got %+v", fromParent)
	}

	fromInside, err := analyzer.CheckPackages(prodDir, []string{"."}, analyzer.Config{NoAutoSchema: true})
	if err != nil {
		t.Fatalf("CheckPackages from inside producer: %v", err)
	}
	if !hasE001(fromInside) {
		t.Fatalf("expected E001 checking . from inside producer with -no-auto-schema, got %+v", fromInside)
	}

	// Part 2: Running from a child directory must still discover the module root's .borrow/ strict policy.
	root2 := t.TempDir()
	subDir := filepath.Join(root2, "sub")
	rootBorrow := filepath.Join(root2, ".borrow")
	for _, d := range []string{subDir, rootBorrow} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root2, "go.mod"), []byte("module example.org/ws\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootBorrow, "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.org/ws/**"]
mode = "strict"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "sub.go"), []byte(`package sub

import "unsafe"

func Bad() unsafe.Pointer { return unsafe.Pointer(nil) }
`), 0o644); err != nil {
		t.Fatal(err)
	}

	fromChild, err := analyzer.CheckPackages(subDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages from child dir: %v", err)
	}
	foundE012 := false
	for _, r := range fromChild {
		for _, d := range r.Diagnostics {
			if d.Code == borrowck.ErrForbiddenUnsafe {
				foundE012 = true
			}
		}
	}
	if !foundE012 {
		t.Fatalf("expected E012 from module root .borrow/ strict policy when invoked from child dir, got %+v", fromChild)
	}
}

func TestCheckSchemasRepoStdlibNoFalseUnresolved(t *testing.T) {
	// Validates transitive stdlib packages (such as bufio.Scanner, net.Dial)
	// directly rather than via partial transitive gc export stubs.
	results, err := analyzer.CheckSchemas("..", []string{"./examples/webapi/..."}, analyzer.Config{
		SchemaPaths: []string{"../examples/webapi/.borrow"},
	})
	if err != nil {
		t.Fatalf("CheckSchemas failed: %v", err)
	}
	for _, res := range results {
		for _, d := range res.Diagnostics {
			t.Errorf("unexpected schema validation error in %q: %s", res.ImportPath, d.Message)
		}
	}
}

func TestNestedBorrowPolicyDiscoveredFromEveryInvocationDir(t *testing.T) {
	root := t.TempDir()
	subDir := filepath.Join(root, "sub")
	subBorrow := filepath.Join(subDir, ".borrow")
	innerDir := filepath.Join(subDir, "inner")
	for _, d := range []string{subDir, subBorrow, innerDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.org/nested\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested sub/.borrow/ enforces strict mode (forbid_raw_pointers -> E013) on sub/**.
	if err := os.WriteFile(filepath.Join(subBorrow, "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.org/nested/sub/**"]
mode = "strict"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(innerDir, "inner.go"), []byte(`package inner

func Bad(p *int) int {
	return *p
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	hasE013 := func(results []analyzer.PackageResult) bool {
		for _, r := range results {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrForbiddenRawPointer {
					return true
				}
			}
		}
		return false
	}

	// 1. Invoked from sub/
	fromSub, err := analyzer.CheckPackages(subDir, []string{"./..."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages from sub/: %v", err)
	}
	if !hasE013(fromSub) {
		t.Fatalf("expected E013 when invoked from sub/, got %+v", fromSub)
	}

	// 2. Invoked from module root (CI pattern: go-borrow ./...)
	fromRoot, err := analyzer.CheckPackages(root, []string{"./..."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages from root: %v", err)
	}
	if !hasE013(fromRoot) {
		t.Fatalf("expected E013 when invoked from module root (./...), got %+v", fromRoot)
	}

	// 3. Invoked from sub/inner/
	fromInner, err := analyzer.CheckPackages(innerDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("CheckPackages from sub/inner/: %v", err)
	}
	if !hasE013(fromInner) {
		t.Fatalf("expected E013 when invoked from sub/inner/, got %+v", fromInner)
	}
}

func TestPerSymbolSchemaCoverageReport(t *testing.T) {
	tmpRoot := t.TempDir()
	extDir := filepath.Join(tmpRoot, "ext")
	appDir := filepath.Join(tmpRoot, "app")
	borrowDir := filepath.Join(appDir, ".borrow")
	for _, d := range []string{extDir, appDir, borrowDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(extDir, "go.mod"), []byte("module example.org/ext\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "ext.go"), []byte(`package ext

type Client struct{}

func NewClient() *Client { return &Client{} }
func (c *Client) Do() {}
func (c *Client) Extra() {}
func Uncovered() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.org/app\n\ngo 1.21\n\nrequire example.org/ext v0.0.0\n\nreplace example.org/ext => ../ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Consumer annotates only NewClient and (*Client).Do, leaving Uncovered and (*Client).Extra unannotated.
	if err := os.WriteFile(filepath.Join(borrowDir, "ext.borrow.toml"), []byte(`version = "1"

[packages."example.org/ext".functions.NewClient]
returns = ["owned"]

[packages."example.org/ext".methods."(*Client).Do"]
receiver = "ref"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import "example.org/ext"

func Run() {
	c := ext.NewClient()
	c.Do()
	c.Do()
	c.Extra()
	ext.Uncovered()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := analyzer.AnalyzeSchemaCoverage(appDir, []string{"."}, analyzer.Config{})
	if err != nil {
		t.Fatalf("AnalyzeSchemaCoverage: %v", err)
	}
	if rep.TotalSymbols != 4 || rep.ContractedSymbols != 2 || rep.InferredSymbols != 2 {
		t.Fatalf("unexpected symbol counts: %+v", rep)
	}
	if rep.TotalCalls != 5 || rep.ContractedCalls != 3 || rep.InferredCalls != 2 {
		t.Fatalf("unexpected call counts: %+v", rep)
	}

	bySym := make(map[string]analyzer.SymbolCoverageEntry, len(rep.Entries))
	for _, e := range rep.Entries {
		bySym[e.Package+"."+e.Symbol] = e
	}
	if e := bySym["example.org/ext.NewClient"]; !e.Contracted || e.CallCount != 1 {
		t.Errorf("expected NewClient contracted (1 call), got %+v", e)
	}
	if e := bySym["example.org/ext.(*Client).Do"]; !e.Contracted || e.CallCount != 2 {
		t.Errorf("expected (*Client).Do contracted (2 calls), got %+v", e)
	}
	if e := bySym["example.org/ext.(*Client).Extra"]; e.Contracted || e.CallCount != 1 {
		t.Errorf("expected (*Client).Extra inferred (1 call), got %+v", e)
	}
	if e := bySym["example.org/ext.Uncovered"]; e.Contracted || e.CallCount != 1 {
		t.Errorf("expected Uncovered inferred (1 call), got %+v", e)
	}
	formatted := rep.Format()
	if !strings.Contains(formatted, "[contract]") || !strings.Contains(formatted, "[inferred]") {
		t.Errorf("expected formatted report to show [contract] and [inferred], got:\n%s", formatted)
	}
}

func TestRedTeamBRound1PolicyAndCoverageHardening(t *testing.T) {
	// B1: Nested subA/.borrow/ disabling "**" must NOT leak into sibling subB in `./...` or via CWD.
	t.Run("NestedBorrowIsolatedFromSiblings", func(t *testing.T) {
		root := t.TempDir()
		rootBorrow := filepath.Join(root, ".borrow")
		subA := filepath.Join(root, "subA")
		subABorrow := filepath.Join(subA, ".borrow")
		subB := filepath.Join(root, "subB")
		for _, d := range []string{rootBorrow, subA, subABorrow, subB} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.org/sib\n\ngo 1.21\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootBorrow, "root.borrow.toml"), []byte("version = \"1\"\n\n[[policies]]\npaths = [\"**\"]\nmode = \"strict\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subABorrow, "local.borrow.toml"), []byte("version = \"1\"\n\n[[policies]]\npaths = [\"**\"]\nmode = \"disabled\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subA, "a.go"), []byte("package subA\n\nimport \"unsafe\"\n\nfunc Ok(p *int) { _ = unsafe.Pointer(p) }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subB, "b.go"), []byte("package subB\n\nimport \"unsafe\"\n\nfunc Bad(p *int) { _ = unsafe.Pointer(p) }\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		resAll, err := analyzer.CheckPackages(root, []string{"./..."}, analyzer.Config{})
		if err != nil {
			t.Fatalf("CheckPackages(./...): %v", err)
		}
		var subADiags, subBE012, subBE013 int
		for _, r := range resAll {
			for _, d := range r.Diagnostics {
				if r.ImportPath == "example.org/sib/subA" {
					subADiags++
				}
				if r.ImportPath == "example.org/sib/subB" {
					if d.Code == borrowck.ErrForbiddenUnsafe {
						subBE012++
					}
					if d.Code == borrowck.ErrForbiddenRawPointer {
						subBE013++
					}
				}
			}
		}
		if subADiags != 0 {
			t.Errorf("expected subA disabled (0 diags), got %d", subADiags)
		}
		if subBE012 == 0 || subBE013 == 0 {
			t.Errorf("expected subB to retain strict E012+E013 despite subA/.borrow/ disabled, got E012=%d E013=%d", subBE012, subBE013)
		}

		// Also verify invoking from subA against ../subB does not leak subA/.borrow/ into subB.
		resCross, err := analyzer.CheckPackages(subA, []string{"../subB"}, analyzer.Config{})
		if err != nil {
			t.Fatalf("CheckPackages(../subB from subA): %v", err)
		}
		var crossE012 bool
		for _, r := range resCross {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrForbiddenUnsafe {
					crossE012 = true
				}
			}
		}
		if !crossE012 {
			t.Errorf("expected E012 on ../subB when invoked from subA, got %+v", resCross)
		}
	})

	// B2 & B3: forbid_raw_pointers catches new(T), m.Ptr(), and arbitrary &secret inside BorrowField;
	// allow_inline_directives=["lifetime"] refuses downgrading own.Own[T] param to ref.
	t.Run("StrictRawPointersAndLifetimeDirectiveHardening", func(t *testing.T) {
		reg, err := schema.DefaultRegistry()
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.LoadTOMLBytes([]byte(`version = "1"

[[policies]]
paths = ["**"]
mode = "strict"
inline_directives = "deny"
allow_inline_directives = ["lifetime"]
`)); err != nil {
			t.Fatal(err)
		}

		src := `package strictpkg

import "github.com/uhvesta/go-borrow/own"

//borrow:params=ref,ref returns=ref:param:1
func Steal(victim own.Own[int], anchor own.Ref[int]) own.Ref[int] {
	victim.Drop()
	return anchor
}

func BypassRaw() {
	p := new(int)
	*p = 1

	o := own.New(10)
	m := o.BorrowMut()
	raw := m.Ptr()
	*raw = 20

	ref := o.Borrow()
	_ = own.BorrowField(ref, func(x *int) *int {
		secret := 42
		a := &secret
		return a
	})
}
`
		fset := token.NewFileSet()
		lp, err := loader.LoadSource(fset, "example.org/strictpkg", "strict.go", src, "..")
		if err != nil {
			t.Fatalf("LoadSource: %v", err)
		}
		res := analyzer.CheckPackage(lp, reg, borrowck.Options{})
		var e013Count, e015Count int
		for _, d := range res.Diagnostics {
			if d.Code == borrowck.ErrForbiddenRawPointer {
				e013Count++
			}
			if d.Code == borrowck.ErrForbiddenInlineDirective {
				e015Count++
			}
		}
		if e013Count < 3 {
			t.Errorf("expected at least 3 E013 diagnostics (new(int), m.Ptr(), &secret in BorrowField), got %d: %+v", e013Count, res.Diagnostics)
		}
		if e015Count == 0 {
			t.Errorf("expected E015 rejecting params=ref downgrade on own.Own[int] under lifetime allowlist, got %+v", res.Diagnostics)
		}
	})

	// B4 & B5 & B6 & B7 & B8: coverage accuracy, check-schema unresolved pkg & params=[], empty pkg rejected, stdlib sentinel, forbid irreversibility.
	t.Run("CoverageCheckSchemaEmptyPkgStdlibSentinelAndForbid", func(t *testing.T) {
		// B6: Empty [packages."..."] rejected by Validate.
		if err := schema.NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n\n[packages.\"example.org/empty\"]\n")); err == nil {
			t.Errorf("expected error for empty [packages.\"example.org/empty\"] section")
		}

		// B7: Consumer file literally named stdlib.borrow.toml cannot silently bypass stdlib producer lock.
		tmpDir := t.TempDir()
		fakeStdlib := filepath.Join(tmpDir, "stdlib.borrow.toml")
		if err := os.WriteFile(fakeStdlib, []byte("version = \"1\"\n\n[packages.\"os\".types.File]\nmode = \"copy\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		regStd, err := schema.DefaultRegistry()
		if err != nil {
			t.Fatal(err)
		}
		regStd.LockExisting()
		if err := regStd.LoadFileWithOptions(fakeStdlib, schema.LoadOptions{ForbidOverrideLocked: true}); err == nil {
			t.Errorf("expected producer-override error when consumer file named stdlib.borrow.toml overrides os.File")
		}

		// B8: forbid -> disabled -> strict must keep LintForbid.
		regPol := schema.NewRegistry()
		if err := regPol.LoadTOMLBytes([]byte(`version = "1"

[[policies]]
paths = ["**"]
mode = "strict"
inline_directives = "forbid"

[[policies]]
paths = ["example.org/sub/**"]
mode = "disabled"

[[policies]]
paths = ["example.org/sub/**"]
mode = "strict"
inline_directives = "allow"
`)); err != nil {
			t.Fatal(err)
		}
		if got := regPol.ResolvePolicy("example.org/sub", false).InlineDirectives; got != schema.LintForbid {
			t.Errorf("expected LintForbid to remain irreversible across disabled->strict, got %q", got)
		}

		// B4 & B5: Coverage handles method expressions, embedded external methods, bound method values,
		// canonicalizes (T).M/(*T).M, skips disabled packages; CheckSchemas catches misspelled packages & params=[].
		ws := t.TempDir()
		extDir := filepath.Join(ws, "ext")
		appDir := filepath.Join(ws, "app")
		disDir := filepath.Join(appDir, "dis")
		borrowDir := filepath.Join(appDir, ".borrow")
		for _, d := range []string{extDir, appDir, disDir, borrowDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(extDir, "go.mod"), []byte("module example.org/ext\n\ngo 1.21\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "ext.go"), []byte("package ext\n\ntype Client struct{}\nfunc (c *Client) Extra() {}\nfunc Variadic(a int, rest ...string) {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.org/app\n\ngo 1.21\n\nrequire example.org/ext v0.0.0\n\nreplace example.org/ext => ../ext\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(borrowDir, "pol.borrow.toml"), []byte("version = \"1\"\n\n[[policies]]\npaths = [\"example.org/app/dis/**\"]\nmode = \"disabled\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import (
	"bytes"
	"os"
	"example.org/ext"
)

type Wrapper struct{ *ext.Client }

func Demo(f *os.File, w Wrapper) {
	_ = (*os.File).Close(f)
	closeFn := f.Close
	_ = closeFn()
	w.Extra()
	var b bytes.Buffer
	_, _ = b.Write(nil)
	bp := &b
	_, _ = bp.Write(nil)
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(disDir, "dis.go"), []byte("package dis\n\nimport \"example.org/ext\"\n\nfunc Ignored(c *ext.Client) { c.Extra() }\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := analyzer.AnalyzeSchemaCoverage(appDir, []string{"./..."}, analyzer.Config{})
		if err != nil {
			t.Fatalf("AnalyzeSchemaCoverage: %v", err)
		}
		byKey := make(map[string]analyzer.SymbolCoverageEntry)
		for _, e := range rep.Entries {
			byKey[e.Package+"."+e.Symbol] = e
		}
		if e, ok := byKey["os.(*File).Close"]; !ok || !e.Contracted || e.CallCount != 2 || e.Kind != "method" {
			t.Errorf("expected os.(*File).Close method contracted with 2 calls (method expr + bound method val), got ok=%v %+v", ok, e)
		}
		if e, ok := byKey["example.org/ext.(*Client).Extra"]; !ok || e.Contracted || e.CallCount != 1 {
			t.Errorf("expected embedded ext.(*Client).Extra inferred with 1 call (disabled pkg excluded), got ok=%v %+v", ok, e)
		}
		if e, ok := byKey["bytes.(*Buffer).Write"]; !ok || !e.Contracted || e.CallCount != 2 {
			t.Errorf("expected single canonical bytes.(*Buffer).Write with 2 calls, got ok=%v %+v", ok, e)
		}

		// B5: CheckSchemas catches misspelled package and explicit params = [] arity mismatch.
		badSchema := filepath.Join(ws, "bad.borrow.toml")
		if err := os.WriteFile(badSchema, []byte(`version = "1"

[packages."net/htp".functions.Nope]
returns = ["copy"]

[packages."example.org/ext".functions.Variadic]
params = []
`), 0o644); err != nil {
			t.Fatal(err)
		}
		schemaRes, err := analyzer.CheckSchemas(appDir, []string{"."}, analyzer.Config{SchemaPaths: []string{badSchema}})
		if err != nil {
			t.Fatalf("CheckSchemas: %v", err)
		}
		var sawUnresolvedPkg, sawParamsMismatch bool
		for _, sr := range schemaRes {
			for _, d := range sr.Diagnostics {
				if strings.Contains(d.Message, "unresolved package \"net/htp\"") {
					sawUnresolvedPkg = true
				}
				if strings.Contains(d.Message, "Variadic") && strings.Contains(d.Message, "0 param(s)") {
					sawParamsMismatch = true
				}
			}
		}
		if !sawUnresolvedPkg {
			t.Errorf("expected E016 for unresolved package net/htp, got %+v", schemaRes)
		}
		if !sawParamsMismatch {
			t.Errorf("expected E016 for ext.Variadic params = [] mismatch, got %+v", schemaRes)
		}
	})
}

func TestRedTeamBRound2PolicySchemaAndCoverage(t *testing.T) {
	rootDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	// B2-1: allow_inline_directives = ["lifetime"] rejects omitted recv/params,
	// unlinked ref returns, borrows_from on copy, and *own.Own[T] as mut.
	t.Run("LifetimeDirectiveHardening", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, ".borrow"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte(fmt.Sprintf(`module example.org/life2

go 1.27.4

require github.com/uhvesta/go-borrow v0.0.0

replace github.com/uhvesta/go-borrow => %s
`, rootDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".borrow", "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["**"]
mode = "strict"
forbid_raw_pointers = false
inline_directives = "deny"
allow_inline_directives = ["lifetime"]
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "life.go"), []byte(`package life2

import (
	"os"

	"github.com/uhvesta/go-borrow/own"
)

type Box struct{ x own.Own[int] }

//borrow:returns=ref:receiver
func (b *Box) Steal(f *os.File, o own.Own[int]) own.Ref[int] {
	_ = f.Close()
	o.Drop()
	return b.x.Borrow()
}

//borrow:params=ref returns=ref:param:0,ref
func Untether(r own.Ref[int]) (own.Ref[int], own.Ref[int]) { return r, r }

//borrow:params=mut,mut returns=ref:param:0
func DropSecond(a, b *own.Own[int]) own.Ref[int] {
	b.Drop()
	return a.Borrow()
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		results, err := analyzer.CheckPackages(ws, []string{"."}, analyzer.Config{})
		if err != nil {
			t.Fatalf("CheckPackages: %v", err)
		}
		e015 := 0
		for _, r := range results {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrForbiddenInlineDirective {
					e015++
				}
			}
		}
		if e015 < 3 {
			t.Fatalf("expected >=3 E015 rejecting all 3 lifetime bypasses, got %d (%+v)", e015, results)
		}

		// Schema validation rejects borrows_from on copy returns.
		badCopyBorrow := schema.NewRegistry()
		if err := badCopyBorrow.LoadTOMLBytes([]byte(`version = "1"
[packages."example.org/p".functions.F]
params = ["ref"]
returns = ["copy:param:0"]
`)); err == nil {
			t.Errorf("expected schema validation error for copy:param:0")
		}
	})

	// B2-2 & B2-7: Promoted producer-locked method override rejected (both runtime lookup
	// and ValidatePackageSchema E016), and Go type aliases rejected in schema validation.
	t.Run("PromotedLockedMethodAndTypeAliasSchema", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, ".borrow"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.org/prom\n\ngo 1.21\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".borrow", "override.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["**"]
mode = "strict"
forbid_raw_pointers = false

[packages."example.org/prom".types.FileAlias]
mode = "copy"

[packages."example.org/prom".methods."(*MyFile).Close"]
receiver = "ref"
returns = ["copy"]
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "prom.go"), []byte(`package prom

import "os"

type FileAlias = os.File
type MyFile struct{ *os.File }

func UseAfterClose() {
	raw, err := os.Open("/dev/null")
	if err != nil {
		return
	}
	mf := &MyFile{File: raw}
	_ = mf.Close()
	_, _ = mf.Stat()
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		results, err := analyzer.CheckPackages(ws, []string{"."}, analyzer.Config{})
		if err != nil {
			t.Fatalf("CheckPackages: %v", err)
		}
		var sawE001, sawPromotedE016, sawAliasE016 bool
		for _, r := range results {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrUseAfterMove {
					sawE001 = true
				}
				if d.Code == borrowck.ErrInvalidSchemaEntry && strings.Contains(d.Message, "promoted producer-locked") {
					sawPromotedE016 = true
				}
				if d.Code == borrowck.ErrInvalidSchemaEntry && strings.Contains(d.Message, "type alias") {
					sawAliasE016 = true
				}
			}
		}
		if !sawE001 || !sawPromotedE016 || !sawAliasE016 {
			t.Fatalf("expected E001=%v, promoted-E016=%v, alias-E016=%v; got %+v", sawE001, sawPromotedE016, sawAliasE016, results)
		}
	})

	// B2-3: forbid_raw_pointers catches own.Mut.Ptr method val/expr, pointer type alias,
	// helper returning *int, and &s.RawPtr.X in BorrowField while allowing valid BorrowField branches/index.
	t.Run("ForbidRawPointersHardening", func(t *testing.T) {
		ws := t.TempDir()
		helperDir := filepath.Join(ws, "helper")
		appDir := filepath.Join(ws, "app")
		borrowDir := filepath.Join(ws, ".borrow")
		for _, d := range []string{helperDir, appDir, borrowDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte(fmt.Sprintf(`module example.org/rawptr

go 1.27.4

require github.com/uhvesta/go-borrow v0.0.0

replace github.com/uhvesta/go-borrow => %s
`, rootDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(borrowDir, "policy.borrow.toml"), []byte(`version = "1"

[[policies]]
paths = ["example.org/rawptr/app/**"]
mode = "strict"
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(helperDir, "helper.go"), []byte(`package helper

type IntPtr = *int
type Holder struct{ Raw *Inner }
type Inner struct{ X int }

func AllocInt() *int { v := 1; return &v }
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(`package app

import (
	"example.org/rawptr/helper"
	"github.com/uhvesta/go-borrow/own"
)

type Pair struct {
	A   int
	B   int
	Arr [2]int
}

func ValidBorrowField(cond bool) int {
	p := own.New(Pair{A: 1, B: 2, Arr: [2]int{3, 4}})
	r1 := own.BorrowField(p.Borrow(), func(s *Pair) *int {
		if cond {
			return &s.A
		}
		return &s.Arr[0]
	})
	return r1.Deref()
}

func BadRawPtrBypasses(x helper.IntPtr) int {
	_ = x
	o := own.New(10)
	m := o.BorrowMut()
	getPtr := m.Ptr
	p := getPtr()
	*p = 99
	q := helper.AllocInt()
	_ = q
	h := own.New(helper.Holder{})
	_ = own.BorrowField(h.Borrow(), func(s *helper.Holder) *int {
		return &s.Raw.X
	})
	return *p
}
`), 0o644); err != nil {
			t.Fatal(err)
		}
		results, err := analyzer.CheckPackages(ws, []string{"./app"}, analyzer.Config{})
		if err != nil {
			t.Fatalf("CheckPackages: %v", err)
		}
		e013 := 0
		for _, r := range results {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrForbiddenRawPointer {
					e013++
					if strings.Contains(d.Message, "Pair") {
						t.Errorf("unexpected E013 on ValidBorrowField: %s", d.Message)
					}
				}
			}
		}
		if e013 < 4 {
			t.Fatalf("expected >=4 E013 diagnostics (alias param, m.Ptr method val, AllocInt, &s.Raw.X), got %d (%+v)", e013, results)
		}
	})

	// B2-4 & B2-5 & B2-6: Coverage cross-package leak + embedded external interface + var binding,
	// symlinked workspace root discovery, and irreversible forbid not downgraded by severity="warning".
	t.Run("CoverageSymlinkAndForbidWarning", func(t *testing.T) {
		ws := t.TempDir()
		realApp := filepath.Join(ws, "real_app")
		linkApp := filepath.Join(ws, "link_app")
		extDir := filepath.Join(ws, "ext")
		subA := filepath.Join(realApp, "subA")
		subB := filepath.Join(realApp, "subB")
		for _, d := range []string{extDir, filepath.Join(realApp, ".borrow"), filepath.Join(subA, ".borrow"), subB} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(realApp, linkApp); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "go.mod"), []byte("module example.org/ext2\n\ngo 1.21\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "ext.go"), []byte("package ext2\n\nfunc DoWork() {}\ntype Runner interface{ Run() }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realApp, "go.mod"), []byte("module example.org/cov2\n\ngo 1.21\n\nrequire example.org/ext2 v0.0.0\n\nreplace example.org/ext2 => ../ext\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Root borrow.toml annotating an external dependency (tests Tier 3b SkipOutOfModule via symlink!).
		if err := os.WriteFile(filepath.Join(realApp, "borrow.toml"), []byte("version = \"1\"\n\n[packages.\"example.org/ext2\".types.Runner]\nmode = \"copy\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Root .borrow/policy.borrow.toml sets forbid; subA/.borrow/ tries severity="warning" + annotates ext2.DoWork.
		if err := os.WriteFile(filepath.Join(realApp, ".borrow", "policy.borrow.toml"), []byte("version = \"1\"\n\n[[policies]]\npaths = [\"**\"]\nmode = \"strict\"\nforbid_raw_pointers = false\nforbid_unannotated_imports = false\ninline_directives = \"forbid\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subA, ".borrow", "local.borrow.toml"), []byte("version = \"1\"\n\n[[policies]]\npaths = [\"example.org/cov2/subA/**\"]\nseverity = \"warning\"\n\n[packages.\"example.org/ext2\".functions.DoWork]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subA, "a.go"), []byte("package subA\n\nimport \"example.org/ext2\"\n\n//borrow:copy\ntype Forbidden struct{}\n\nfunc A() { var fn = ext2.DoWork; fn() }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subB, "b.go"), []byte("package subB\n\nimport \"example.org/ext2\"\n\ntype LocalStream interface{ ext2.Runner }\n\nfunc B(ls LocalStream) { ext2.DoWork(); ext2.DoWork(); ls.Run() }\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// CheckPackages invoked through symlinked path linkApp must discover subA/.borrow/
		// without crashing on root borrow.toml, and must keep E015 at severity="error"!
		results, err := analyzer.CheckPackages(linkApp, []string{"./..."}, analyzer.Config{})
		if err != nil {
			t.Fatalf("CheckPackages via symlink: %v", err)
		}
		var sawForbidError bool
		for _, r := range results {
			for _, d := range r.Diagnostics {
				if d.Code == borrowck.ErrForbiddenInlineDirective {
					if d.Severity != "error" {
						t.Errorf("expected irreversible E015 to remain severity=error under severity=warning, got %q", d.Severity)
					}
					sawForbidError = true
				}
			}
		}
		if !sawForbidError {
			t.Fatalf("expected E015 error in subA, got %+v", results)
		}

		// AnalyzeSchemaCoverage via symlink: subA has 1 contracted DoWork call (via var fn),
		// subB has 2 inferred DoWork calls + 1 inferred embedded ext2.Runner.Run call.
		rep, err := analyzer.AnalyzeSchemaCoverage(linkApp, []string{"./..."}, analyzer.Config{})
		if err != nil {
			t.Fatalf("AnalyzeSchemaCoverage via symlink: %v", err)
		}
		if rep.ContractedCalls != 1 || rep.InferredCalls != 3 {
			t.Fatalf("expected ContractedCalls=1, InferredCalls=3 (no cross-pkg leak, embedded iface counted, var binding counted), got %+v", rep)
		}
		byKey := make(map[string]analyzer.SymbolCoverageEntry)
		for _, e := range rep.Entries {
			byKey[e.Package+"."+e.Symbol] = e
		}
		if e, ok := byKey["example.org/ext2.DoWork"]; !ok || e.Contracted || e.CallCount != 3 {
			t.Errorf("expected ext2.DoWork partially-inferred (Contracted=false, CallCount=3), got ok=%v %+v", ok, e)
		}
		if e, ok := byKey["example.org/ext2.(Runner).Run"]; !ok || e.Contracted || e.CallCount != 1 {
			t.Errorf("expected embedded external interface ext2.(Runner).Run inferred with 1 call, got ok=%v %+v", ok, e)
		}
	})
}

func TestCheckLoadedAuthorSchemaSetsAndExtraSchemas(t *testing.T) {
	tmp := t.TempDir()

	// Create a loaded package using an external-looking import path via LoadSource.
	lp, err := loader.LoadSource(nil, "example.org/app", filepath.Join(tmp, "app.go"), `package app

import "os"

func LeakFile() {
	f, err := os.Open("x")
	if err != nil {
		return
	}
	_ = f
}
`, "..")
	if err != nil {
		t.Fatalf("LoadSource failed: %v", err)
	}

	// 1. AuthorSchemaSets: valid module-scoped author schema with an ignored [[policies]] block.
	authorFile := filepath.Join(tmp, "author.borrow.toml")
	if err := os.WriteFile(authorFile, []byte(`version = "1"

[[policies]]
paths = ["**"]
mode = "disabled"

[packages."github.com/example/foo".types.Client]
mode = "owned"
must_drop = true
drop_methods = ["Close"]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. ExtraSchemaPaths: community bundle with an ignored [[policies]] block and an unannotated package.
	extraFile := filepath.Join(tmp, "community.borrow.toml")
	if err := os.WriteFile(extraFile, []byte(`version = "1"

[[policies]]
paths = ["**"]
mode = "disabled"

[packages."github.com/example/bar".types.Conn]
mode = "shared"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Consumer schema overriding ExtraSchemaPaths (allowed!) and keeping strict_drops active.
	consumerFile := filepath.Join(tmp, "consumer.borrow.toml")
	if err := os.WriteFile(consumerFile, []byte(`version = "1"

[packages."github.com/example/bar".types.Conn]
mode = "owned"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	results, err := analyzer.CheckLoaded([]*loader.LoadedPackage{lp}, analyzer.Config{
		StrictDrops: true,
		AuthorSchemaSets: []analyzer.AuthorSchemaSet{
			{Module: "github.com/example/foo", Files: []string{authorFile}},
		},
		ExtraSchemaPaths: []string{extraFile},
		SchemaPaths:      []string{consumerFile},
	})
	if err != nil {
		t.Fatalf("CheckLoaded failed: %v", err)
	}
	// Both authorFile and extraFile had mode="disabled" policies, which MUST be ignored;
	// therefore LeakFile MUST still report E008!
	foundE008 := false
	for _, r := range results {
		for _, d := range r.Diagnostics {
			if d.Code == borrowck.ErrMustDropLeak {
				foundE008 = true
			}
		}
	}
	if !foundE008 {
		t.Fatalf("expected E008 (author/extra [[policies]] must be ignored), got %+v", results)
	}

	// 4. Consumer schema attempting to override a symbol locked by AuthorSchemaSets must fail.
	badOverride := filepath.Join(tmp, "bad_override.borrow.toml")
	if err := os.WriteFile(badOverride, []byte(`version = "1"

[packages."github.com/example/foo".types.Client]
mode = "copy"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = analyzer.CheckLoaded([]*loader.LoadedPackage{lp}, analyzer.Config{
		AuthorSchemaSets: []analyzer.AuthorSchemaSet{
			{Module: "github.com/example/foo", Files: []string{authorFile}},
		},
		SchemaPaths: []string{badOverride},
	})
	if err == nil || !strings.Contains(err.Error(), "cannot override producer-defined") {
		t.Fatalf("expected locked-override error against AuthorSchemaSets, got: %v", err)
	}

	// 5. Out-of-module annotation inside AuthorSchemaSets must fail.
	outOfMod := filepath.Join(tmp, "out_of_mod.borrow.toml")
	if err := os.WriteFile(outOfMod, []byte(`version = "1"

[packages."github.com/other/pkg".types.Thing]
mode = "owned"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = analyzer.CheckLoaded([]*loader.LoadedPackage{lp}, analyzer.Config{
		AuthorSchemaSets: []analyzer.AuthorSchemaSet{
			{Module: "github.com/example/foo", Files: []string{outOfMod}},
		},
	})
	if err == nil {
		t.Fatalf("expected out-of-module scope error for AuthorSchemaSets")
	}

	// 6. Nested module boundary across OtherModules must be enforced.
	nestedFile := filepath.Join(tmp, "nested.borrow.toml")
	if err := os.WriteFile(nestedFile, []byte(`version = "1"

[packages."github.com/example/foo/v2/sub".types.V2Thing]
mode = "owned"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = analyzer.CheckLoaded([]*loader.LoadedPackage{lp}, analyzer.Config{
		AuthorSchemaSets: []analyzer.AuthorSchemaSet{
			{Module: "github.com/example/foo", Files: []string{nestedFile}},
			{Module: "github.com/example/foo/v2", Files: []string{}},
		},
	})
	if err == nil {
		t.Fatalf("expected nested-module scope error when OtherModules contains github.com/example/foo/v2")
	}
}


