package analyzer_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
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

