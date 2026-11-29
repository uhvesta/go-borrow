package goborrow_test

import (
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uhvesta/go-borrow/borrowck"
	"github.com/uhvesta/go-borrow/ir"
	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

// checkSourceResult holds diagnostics and the FileSet produced by checkSource.
type checkSourceResult struct {
	fset  *token.FileSet
	diags []borrowck.Diagnostic
}

// checkSource parses, type-checks, lowers, and borrow-checks an in-memory Go
// source file using the default stdlib registry plus any auto-discovered
// schemas from imported packages and optional extra schema files.
func checkSource(t *testing.T, src string, opts borrowck.Options, extraSchemaFiles ...string) checkSourceResult {
	t.Helper()

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	fset := token.NewFileSet()
	lp, err := loader.LoadSource(fset, "testpkg", "test.go", src, wd)
	if err != nil {
		t.Fatalf("loader.LoadSource failed: %v", err)
	}

	reg, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("schema.DefaultRegistry failed: %v", err)
	}

	// Discover author-shipped schemas from imported packages (e.g. pool.borrow.toml).
	seenDirs := make(map[string]struct{})
	for _, dir := range lp.ImportDirs {
		clean := filepath.Clean(dir)
		if _, ok := seenDirs[clean]; ok {
			continue
		}
		seenDirs[clean] = struct{}{}
		if err := reg.DiscoverDir(clean); err != nil {
			t.Fatalf("reg.DiscoverDir(%q) failed: %v", clean, err)
		}
	}

	// Apply explicit consumer schema overlays (TOML or YAML).
	for _, sf := range extraSchemaFiles {
		if err := reg.LoadFile(sf); err != nil {
			t.Fatalf("reg.LoadFile(%q) failed: %v", sf, err)
		}
	}

	fns := ir.BuildPackage(lp.Fset, lp.Files, lp.Info, reg)
	var allDiags []borrowck.Diagnostic
	for _, fn := range fns {
		diags := borrowck.CheckFunction(fn, opts)
		allDiags = append(allDiags, diags...)
	}

	return checkSourceResult{
		fset:  lp.Fset,
		diags: allDiags,
	}
}

func formatDiags(r checkSourceResult) string {
	if len(r.diags) == 0 {
		return "(none)"
	}
	var b strings.Builder
	for _, d := range r.diags {
		b.WriteString("\n  ")
		b.WriteString(d.Format(r.fset))
	}
	return b.String()
}

func assertNoDiags(t *testing.T, r checkSourceResult) {
	t.Helper()
	if len(r.diags) != 0 {
		t.Fatalf("expected 0 diagnostics, got %d:%s", len(r.diags), formatDiags(r))
	}
}

func assertHasCode(t *testing.T, r checkSourceResult, wantCode string) {
	t.Helper()
	for _, d := range r.diags {
		if d.Code == wantCode {
			return
		}
	}
	t.Fatalf("expected diagnostic code %s, got:%s", wantCode, formatDiags(r))
}

func assertHasAnyCode(t *testing.T, r checkSourceResult, wantCodes ...string) {
	t.Helper()
	for _, d := range r.diags {
		for _, want := range wantCodes {
			if d.Code == want {
				return
			}
		}
	}
	t.Fatalf("expected one of diagnostic codes %v, got:%s", wantCodes, formatDiags(r))
}

// -----------------------------------------------------------------------------
// 1. Generic own ownership & NLL
// -----------------------------------------------------------------------------

func TestOwnOwnershipAndNLL(t *testing.T) {
	t.Run("ValidNLL", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func validNLL() {
	buf := own.New([]byte("hi"))
	r := buf.Borrow()
	_ = r.Deref()
	buf.Set([]byte("bye"))
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})

	t.Run("E001_UseAfterMove_Assign", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func useAfterAssignMove() int {
	a := own.New(10)
	b := a
	_ = b.Get()
	return a.Get()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("E001_UseAfterMove_ExplicitMove", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func useAfterExplicitMove() int {
	a := own.New(10)
	b := own.Move(a)
	_ = b.Get()
	r := a.Borrow()
	return r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("E001_UseAfterMove_PassByValue", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func take(x own.Own[int]) {
	_ = x.Get()
}

func useAfterPass() int {
	a := own.New(42)
	take(a)
	return a.Get()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("E002_DoubleMove_Sequential", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func doubleMove() {
	a := own.New(1)
	b := own.Move(a)
	c := own.Move(a)
	_ = b.Get()
	_ = c.Get()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDoubleMove)
	})

	t.Run("E002_DoubleMove_InLoop", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func moveInLoop() {
	a := own.New(1)
	for i := 0; i < 3; i++ {
		b := own.Move(a)
		_ = b.Get()
	}
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDoubleMove)
	})

	t.Run("E003_BorrowConflict_SharedAndMut", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func sharedAndMutConflict() int {
	x := own.New(1)
	r := x.Borrow()
	m := x.BorrowMut()
	m.Set(2)
	return r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrBorrowConflict)
	})

	t.Run("E003_BorrowConflict_TwoMutBorrows", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func twoMutBorrows() {
	x := own.New(1)
	m1 := x.BorrowMut()
	m2 := x.BorrowMut()
	m1.Set(2)
	m2.Set(3)
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrBorrowConflict)
	})

	t.Run("E004_MutateWhileBorrowed", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func mutateWhileBorrowed() {
	x := own.New(1)
	r := x.Borrow()
	x.Set(2)
	_ = r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("E005_ReadWhileMutBorrowed", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func readWhileMutBorrowed() {
	x := own.New(1)
	m := x.BorrowMut()
	_ = x.Get()
	m.Set(2)
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrReadWhileMutBorrowed)
	})

	t.Run("E006_MoveWhileBorrowed", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func moveWhileBorrowed() {
	x := own.New(1)
	r := x.Borrow()
	x.Drop()
	_ = r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMoveWhileBorrowed)
	})

	t.Run("E004_TransitiveReborrowConflict", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func transitiveReborrowConflict() {
	x := own.New(1)
	r := x.Borrow()
	r2 := r.Reborrow()
	x.Set(2)
	_ = r2.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("E007_DanglingBorrow", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func danglingBorrow() own.Ref[int] {
	x := own.New(42)
	return x.Borrow()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDanglingBorrow)
	})

	t.Run("E009_GoroutineBorrowEscape", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func goroutineBorrowEscape() {
	x := own.New(42)
	r := x.Borrow()
	go func() {
		_ = r.Deref()
	}()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrGoroutineBorrowEscape)
	})

	t.Run("ValidGoroutineSharedCapture", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func goroutineSharedCapture() {
	s := own.NewShared(42)
	go func() {
		_ = s.Deref()
	}()
	_ = s.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})
}

// -----------------------------------------------------------------------------
// 2. Retroactive stdlib schema (stdlib.borrow.toml)
// -----------------------------------------------------------------------------

func TestStdlibRetroactiveSchema(t *testing.T) {
	t.Run("OsFile_E001_UseAfterClose", func(t *testing.T) {
		src := `package testpkg

import "os"

func useAfterClose(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_ = f.Close()
	buf := make([]byte, 16)
	_, err = f.Read(buf)
	return err
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("OsFile_E002_DoubleClose", func(t *testing.T) {
		src := `package testpkg

import "os"

func doubleClose(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_ = f.Close()
	return f.Close()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDoubleMove)
	})

	t.Run("OsFile_E008_Leak", func(t *testing.T) {
		src := `package testpkg

import "os"

func leakFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	buf := make([]byte, 8)
	_, err = f.Read(buf)
	return err
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertHasCode(t, res, borrowck.ErrMustDropLeak)
	})

	t.Run("OsFile_ValidDeferClose", func(t *testing.T) {
		src := `package testpkg

import "os"

func validDeferClose(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 8)
	_, err = f.Read(buf)
	return err
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertNoDiags(t, res)
	})

	t.Run("BytesBuffer_Invalidation", func(t *testing.T) {
		src := `package testpkg

import "bytes"

func bufferInvalidation() int {
	b := bytes.NewBufferString("hello")
	view := b.Bytes()
	_, _ = b.WriteString("x")
	return len(view)
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasAnyCode(t, res, borrowck.ErrMutateWhileBorrowed, borrowck.ErrBorrowConflict)
	})

	t.Run("BytesBuffer_ValidNLL", func(t *testing.T) {
		src := `package testpkg

import "bytes"

func bufferValidNLL() {
	b := bytes.NewBufferString("hello")
	view := b.Bytes()
	_ = len(view)
	_, _ = b.WriteString("x")
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})
}

// -----------------------------------------------------------------------------
// 3. Author-shipped TOML + Consumer YAML 3rd-party schemas
// -----------------------------------------------------------------------------

func TestThirdPartyTOMLAndConsumerYAMLOverlay(t *testing.T) {
	t.Run("Pool_E001_UseAfterRelease", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/examples/thirdparty/pool"

func useAfterRelease(p *pool.Pool) error {
	conn, err := p.Acquire()
	if err != nil {
		return err
	}
	_ = conn.Release()
	_, err = conn.Query("SELECT 1")
	return err
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("Pool_E008_MissingRelease", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/examples/thirdparty/pool"

func missingRelease(p *pool.Pool) error {
	conn, err := p.Acquire()
	if err != nil {
		return err
	}
	_, err = conn.Query("SELECT 1")
	return err
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertHasCode(t, res, borrowck.ErrMustDropLeak)
	})

	t.Run("Pool_E004_ExecWhileBufferViewLive", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/examples/thirdparty/pool"

func execWhileBufferLive(p *pool.Pool) (int, error) {
	conn, err := p.Acquire()
	if err != nil {
		return 0, err
	}
	defer conn.Release()

	view := conn.Buffer()
	_ = conn.Exec("INSERT INTO items VALUES (1)")
	return len(view), nil
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("Pool_ValidNLLWithDeferRelease", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/examples/thirdparty/pool"

func validPoolUsage(p *pool.Pool) error {
	conn, err := p.Acquire()
	if err != nil {
		return err
	}
	defer conn.Release()

	view := conn.Buffer()
	_ = len(view)
	return conn.Exec("INSERT INTO items VALUES (1)")
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertNoDiags(t, res)
	})

	t.Run("ConsumerYAMLOverlay_TightensMethodRule", func(t *testing.T) {
		// In author-shipped pool.borrow.toml, (*Conn).Query has receiver = "ref",
		// so calling Query while holding Buffer() is allowed.
		src := `package testpkg

import "github.com/uhvesta/go-borrow/examples/thirdparty/pool"

func queryWhileBufferLive(p *pool.Pool) (int, error) {
	conn, err := p.Acquire()
	if err != nil {
		return 0, err
	}
	defer conn.Release()

	view := conn.Buffer()
	_, _ = conn.Query("SELECT 1")
	return len(view), nil
}
`
		// Baseline with only author-shipped pool.borrow.toml: 0 errors.
		baseline := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertNoDiags(t, baseline)

		// Consumer YAML overlay overrides (*Conn).Query receiver from "ref" to "mut".
		yamlPath := filepath.Join(t.TempDir(), "pool-override.borrow.yaml")
		yamlOverlay := `version: "1"
packages:
  "github.com/uhvesta/go-borrow/examples/thirdparty/pool":
    methods:
      "(*Conn).Query":
        receiver: mut
        params: [copy]
        returns: [copy, copy]
`
		if err := os.WriteFile(yamlPath, []byte(yamlOverlay), 0o600); err != nil {
			t.Fatalf("write YAML overlay: %v", err)
		}

		// With YAML overlay applied on top of TOML, Query now mutates while Buffer()
		// is borrowed -> E004!
		overridden := checkSource(t, src, borrowck.Options{StrictDrops: true}, yamlPath)
		assertHasCode(t, overridden, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("ConsumerYAMLOverlay_OverridesTypeRule", func(t *testing.T) {
		// In author-shipped pool.borrow.toml, Conn has must_drop = true.
		// A consumer YAML overlay setting must_drop: false suppresses E008.
		src := `package testpkg

import "github.com/uhvesta/go-borrow/examples/thirdparty/pool"

func unclosedConn(p *pool.Pool) error {
	conn, err := p.Acquire()
	if err != nil {
		return err
	}
	_, err = conn.Query("SELECT 1")
	return err
}
`
		// Baseline with author TOML reports E008.
		baseline := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertHasCode(t, baseline, borrowck.ErrMustDropLeak)

		yamlPath := filepath.Join(t.TempDir(), "conn-relax.borrow.yaml")
		yamlOverlay := `version: "1"
packages:
  "github.com/uhvesta/go-borrow/examples/thirdparty/pool":
    types:
      Conn:
        mode: owned
        must_drop: false
        drop_methods: [Release]
`
		if err := os.WriteFile(yamlPath, []byte(yamlOverlay), 0o600); err != nil {
			t.Fatalf("write YAML overlay: %v", err)
		}

		overridden := checkSource(t, src, borrowck.Options{StrictDrops: true}, yamlPath)
		assertNoDiags(t, overridden)
	})
}

// -----------------------------------------------------------------------------
// 4. Self-check (dogfooding)
// -----------------------------------------------------------------------------

func TestSelfCheckDogfooding(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	// Inside Bazel's runfiles sandbox, files (including go:embed targets like
	// schema/stdlib.borrow.toml) are symlinks, which `go list` rejects for
	// go:embed. Materialize regular files into a temp dir when needed.
	if fi, lerr := os.Lstat(filepath.Join(wd, "schema", "stdlib.borrow.toml")); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		wd = materializeWorkspace(t, wd)
	}

	patterns := []string{
		"./own/...",
		"./schema/...",
		"./ir/...",
		"./borrowck/...",
		"./loader/...",
		"./cmd/...",
		"./examples/...",
	}

	pkgs, err := loader.LoadPackages(wd, patterns)
	if err != nil {
		t.Fatalf("loader.LoadPackages(%v) failed: %v", patterns, err)
	}
	if len(pkgs) == 0 {
		t.Fatal("expected at least one package to be loaded")
	}

	reg, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("schema.DefaultRegistry failed: %v", err)
	}

	seenDirs := make(map[string]struct{})
	discover := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, ok := seenDirs[clean]; ok {
			return
		}
		seenDirs[clean] = struct{}{}
		if err := reg.DiscoverDir(clean); err != nil {
			t.Fatalf("reg.DiscoverDir(%q) failed: %v", clean, err)
		}
	}

	for _, pkg := range pkgs {
		for _, impDir := range pkg.ImportDirs {
			discover(impDir)
		}
	}
	for _, pkg := range pkgs {
		discover(pkg.Dir)
	}

	opts := borrowck.Options{StrictDrops: true}
	var failures []string

	for _, pkg := range pkgs {
		fns := ir.BuildPackage(pkg.Fset, pkg.Files, pkg.Info, reg)
		for _, fn := range fns {
			diags := borrowck.CheckFunction(fn, opts)
			for _, d := range diags {
				failures = append(failures, pkg.ImportPath+": "+d.Format(pkg.Fset))
			}
		}
	}

	if len(failures) > 0 {
		t.Fatalf("self-check reported %d unexpected diagnostic(s):\n%s",
			len(failures), strings.Join(failures, "\n"))
	}
}

func materializeWorkspace(t *testing.T, srcRoot string) string {
	t.Helper()
	dstRoot := t.TempDir()
	err := filepath.WalkDir(srcRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// Skip bazel output/external dirs if present.
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), "bazel-") || d.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dstRoot, rel), 0o755)
		}
		// Only materialize files needed for Go loading and schemas.
		ext := filepath.Ext(d.Name())
		if d.Name() != "go.mod" && ext != ".go" && ext != ".toml" && ext != ".yaml" && ext != ".yml" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	})
	if err != nil {
		t.Fatalf("materializeWorkspace: %v", err)
	}
	return dstRoot
}

