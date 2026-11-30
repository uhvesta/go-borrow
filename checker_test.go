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
	if err := reg.DiscoverDirRecursive(filepath.Join(wd, "examples", "webapi", ".borrow")); err != nil {
		t.Fatalf("reg.DiscoverDirRecursive(examples/webapi/.borrow) failed: %v", err)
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
		// Only materialize files needed for Go loading, vendored deps, and schemas.
		ext := filepath.Ext(d.Name())
		if d.Name() != "go.mod" && d.Name() != "go.sum" && d.Name() != "modules.txt" && ext != ".go" && ext != ".toml" && ext != ".yaml" && ext != ".yml" {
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

// -----------------------------------------------------------------------------
// 5. Soundness (E010/E011), Struct Borrows, Closures, Interfaces, Directives, Polonius
// -----------------------------------------------------------------------------

func TestSoundnessAndAdvancedBorrowChecking(t *testing.T) {
	t.Run("E010_ShallowCopySlice", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func bad() {
	x := own.New([]byte("hi"))
	r := x.Borrow()
	alias := r.Deref()
	_ = alias
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrShallowCopyAlias)
	})

	t.Run("E010_ShallowCopyReturn", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func bad(r own.Ref[map[string]int]) map[string]int {
	return r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrShallowCopyAlias)
	})

	t.Run("Valid_CopyableValueStructAndProjection", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type Record struct {
	Key     string
	Value   string
	Version int
}

type Store struct {
	data map[string]Record
}

func ok(r own.Ref[Store], rr own.Ref[Record], m own.Mut[Store]) (Record, int) {
	rec := rr.Deref()
	_ = r.Deref().data["k"]
	n := len(r.Deref().data)
	m.Ptr().data["k"] = rec
	return rec, n
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})

	t.Run("E011_RawPointerEscapeAssign", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func bad(m own.Mut[int]) {
	p := m.Ptr()
	*p = 42
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrRawPointerEscape)
	})

	t.Run("E011_RawPointerEscapeArg", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func take(p *int) { *p = 1 }

func bad(m own.Mut[int]) {
	take(m.Ptr())
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrRawPointerEscape)
	})

	t.Run("Valid_OwnWithAndWithMut", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func ok() int {
	x := own.New([]int{1, 2, 3})
	n := own.With(x.Borrow(), func(s *[]int) int {
		return len(*s)
	})
	own.WithMutDo(x.BorrowMut(), func(s *[]int) {
		*s = append(*s, 4)
	})
	return n
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})

	t.Run("StructBorrow_E004_MutateWhileStoredInStruct", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type View struct {
	Data own.Ref[int]
}

func bad() int {
	x := own.New(1)
	v := View{Data: x.Borrow()}
	x.Set(2)
	return v.Data.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("StructBorrow_E007_DanglingReturn", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type View struct {
	Data own.Ref[int]
}

func bad() View {
	x := own.New(1)
	return View{Data: x.Borrow()}
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDanglingBorrow)
	})

	t.Run("Closure_E004_MutateWhileCaptured", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func bad() int {
	x := own.New(1)
	r := x.Borrow()
	cb := func() int { return r.Deref() }
	x.Set(2)
	return cb()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("Closure_E007_DanglingReturn", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func bad() func() int {
	x := own.New(1)
	r := x.Borrow()
	return func() int { return r.Deref() }
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDanglingBorrow)
	})

	t.Run("Closure_BodyCheckedForBorrowError", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func bad() {
	x := own.New(1)
	_ = own.With(x.Borrow(), func(_ *int) int {
		a := own.New(10)
		b := a
		_ = b.Get()
		return a.Get() // E001 inside closure!
	})
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("DeferFunc_SatisfiesMustDrop", func(t *testing.T) {
		src := `package testpkg

import "os"

func ok(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	buf := make([]byte, 8)
	_, err = f.Read(buf)
	return err
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertNoDiags(t, res)
	})

	t.Run("InterfaceDispatch_NetConnAndIoCloser", func(t *testing.T) {
		src := `package testpkg

import (
	"io"
	"net"
)

func badConn(c net.Conn) error {
	_ = c.Close()
	buf := make([]byte, 8)
	_, err := c.Read(buf) // E001 use after close
	return err
}

func badCloser(c io.Closer) error {
	_ = c.Close()
	return c.Close() // E002 double close
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
		assertHasCode(t, res, borrowck.ErrDoubleMove)
	})

	t.Run("IntraPackageBorrowDirective_NamedLifetime", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

//borrow:params=ref,ref returns=ref:param:0
func pickFirst(a own.Ref[int], b own.Ref[int]) own.Ref[int] {
	_ = b.Deref()
	return a.Reborrow()
}

func okMutateSecond() int {
	x := own.New(1)
	y := own.New(2)
	res := pickFirst(x.Borrow(), y.Borrow())
	y.Set(99) // allowed: res only borrows from param:0 (x)
	return res.Deref()
}

func badMutateFirst() int {
	x := own.New(1)
	y := own.New(2)
	res := pickFirst(x.Borrow(), y.Borrow())
	x.Set(99) // E004: res borrows from param:0 (x)
	return res.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		if len(res.diags) != 1 || res.diags[0].Code != borrowck.ErrMutateWhileBorrowed || res.diags[0].FuncName != "badMutateFirst" {
			t.Fatalf("expected single E004 in badMutateFirst, got:%s", formatDiags(res))
		}
	})

	t.Run("Polonius_GetOrInsert_Valid", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func getVal(r own.Ref[int]) (own.Ref[int], bool) {
	if r.Deref() > 0 {
		return r.Reborrow(), true
	}
	return r.Reborrow(), false
}

func insertVal(m own.Mut[int]) {
	m.Set(42)
}

func getOrInsert(m *own.Own[int]) own.Ref[int] {
	if v, ok := getVal(m.Borrow()); ok {
		return v
	}
	insertVal(m.BorrowMut())
	return m.Borrow()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})

	t.Run("CopyingOwnMutPreservesExclusivity", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func copyMut() {
	x := own.New(1)
	a := x.BorrowMut()
	b := a
	a.Set(2)
	b.Set(3)
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
	})

	t.Run("ReturnedBorrowAmbiguousTracksAllBorrowParams", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func second(a, b own.Ref[int]) own.Ref[int] { return b }

func mutateSecond() {
	x, y := own.New(1), own.New(2)
	r := second(x.Borrow(), y.Borrow())
	y.Set(3)
	_ = r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("ReturnedBorrowExplicitParam1AllowsMutatingParam0", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

//borrow:params=ref,ref returns=ref:param:1
func second(a, b own.Ref[int]) own.Ref[int] { return b }

func mutateFirstOnly() {
	x, y := own.New(1), own.New(2)
	r := second(x.Borrow(), y.Borrow())
	x.Set(3)
	_ = r.Deref()
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertNoDiags(t, res)
	})

	t.Run("ReadOnlyWithCallbackForbidsMutation", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func mutateInWith() int {
	x := own.New(1)
	r := x.Borrow()
	return own.With(r, func(p *int) int {
		*p = 2
		return *p
	})
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("SharedDerefForbidsMapMutationAndShallowCopy", func(t *testing.T) {
		srcWrite := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func mutateSharedMap() {
	s := own.NewShared(map[string]int{})
	s.Deref()["count"] = 1
}
`
		assertHasCode(t, checkSource(t, srcWrite, borrowck.Options{}), borrowck.ErrMutateWhileBorrowed)

		srcDelete := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func deleteSharedMap() {
	s := own.NewShared(map[string]int{})
	delete(s.Deref(), "count")
}
`
		assertHasCode(t, checkSource(t, srcDelete, borrowck.Options{}), borrowck.ErrMutateWhileBorrowed)

		srcAlias := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func aliasSharedMap() {
	s := own.NewShared(map[string]int{})
	m := s.Deref()
	_ = m
}
`
		assertHasCode(t, checkSource(t, srcAlias, borrowck.Options{}), borrowck.ErrShallowCopyAlias)
	})

	t.Run("ConditionalMustDropOnOneBranchReportsE008", func(t *testing.T) {
		srcBranch := `package testpkg

import "os"

func read(closeIt bool) {
	f, err := os.Open("data")
	if err != nil {
		return
	}
	if closeIt {
		_ = f.Close()
	}
}
`
		assertHasCode(t, checkSource(t, srcBranch, borrowck.Options{StrictDrops: true}), borrowck.ErrMustDropLeak)

		srcDeferCond := `package testpkg

import "os"

func readDeferCond(closeIt bool) {
	f, err := os.Open("data")
	if err != nil {
		return
	}
	defer func() {
		if closeIt {
			_ = f.Close()
		}
	}()
}
`
		assertHasCode(t, checkSource(t, srcDeferCond, borrowck.Options{StrictDrops: true}), borrowck.ErrMustDropLeak)

		srcDeferEarlyRet := `package testpkg

import "os"

func readDeferEarlyRet(skip bool) {
	f, err := os.Open("data")
	if err != nil {
		return
	}
	defer func() {
		if skip {
			return
		}
		_ = f.Close()
	}()
}
`
		assertHasCode(t, checkSource(t, srcDeferEarlyRet, borrowck.Options{StrictDrops: true}), borrowck.ErrMustDropLeak)

		srcDeferUncond := `package testpkg

import "os"

func readDeferIfInit() {
	f, err := os.Open("data")
	if err != nil {
		return
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			_ = cerr
		}
	}()
}
`
		assertNoDiags(t, checkSource(t, srcDeferUncond, borrowck.Options{StrictDrops: true}))
	})

	t.Run("TwoExclusiveBorrowsInSingleCall", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func useTwo(a, b own.Mut[int]) {
	a.Set(1)
	b.Set(2)
}

func bad() {
	x := own.New(0)
	useTwo(x.BorrowMut(), x.BorrowMut())
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrBorrowConflict)
	})

	t.Run("DeclaredReturnOriginCheckedAgainstBody", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

//borrow:params=ref,ref returns=ref:param:0
func lies(a, b own.Ref[int]) own.Ref[int] {
	return b
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDanglingBorrow)
	})

	t.Run("ReassignErasesLiveLoanOrOpenResource", func(t *testing.T) {
		srcLoan := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func overwriteBorrowed() int {
	x := own.New(1)
	r := x.Borrow()
	x = own.New(2)
	return r.Deref()
}
`
		assertHasCode(t, checkSource(t, srcLoan, borrowck.Options{}), borrowck.ErrMutateWhileBorrowed)

		srcDrop := `package testpkg

import "os"

func overwriteOpenFile() error {
	f, err := os.Open("a")
	if err != nil {
		return err
	}
	f, err = os.Open("b")
	if err != nil {
		return err
	}
	return f.Close()
}
`
		assertHasCode(t, checkSource(t, srcDrop, borrowck.Options{StrictDrops: true}), borrowck.ErrMustDropLeak)
	})

	t.Run("WithCallbackCannotReturnWritableSliceAlias", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func escapeSliceFromWith() {
	x := own.New([]byte("hi"))
	r := x.Borrow()
	alias := own.With(r, func(p *[]byte) []byte {
		return *p
	})
	alias[0] = 'X'
	_ = r.Deref()
}
`
		assertHasAnyCode(t, checkSource(t, src, borrowck.Options{}), borrowck.ErrShallowCopyAlias, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("ConcurrencyChannelSendBorrowAndNewSharedMapAlias", func(t *testing.T) {
		srcChan := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func sendBorrow(ch chan own.Ref[int]) {
	x := own.New(1)
	ch <- x.Borrow()
	x.Set(2)
}
`
		assertHasCode(t, checkSource(t, srcChan, borrowck.Options{}), borrowck.ErrGoroutineBorrowEscape)

		srcSharedMap := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func aliasSharedInput() {
	m := map[string]int{"a": 1}
	s := own.NewShared(m)
	m["a"] = 2
	_ = s.Deref()["a"]
}
`
		assertHasCode(t, checkSource(t, srcSharedMap, borrowck.Options{}), borrowck.ErrUseAfterMove)
	})

	t.Run("ExternalMutAnnotationsEnforceExclusivityAcrossArgs", func(t *testing.T) {
		src := `package testpkg

//borrow:params=mut,mut
func Dual(a, b []byte) {
	if len(a) > 0 && len(b) > 0 {
		a[0] = b[0]
	}
}

//borrow:params=ref,mut
func ReadWrite(src, dst []byte) {
	if len(src) > 0 && len(dst) > 0 {
		dst[0] = src[0]
	}
}

func badDualMut() {
	buf := make([]byte, 4)
	Dual(buf, buf)
}

func badRefMut() {
	buf := make([]byte, 4)
	ReadWrite(buf, buf)
}

func okDisjoint() {
	a := make([]byte, 4)
	b := make([]byte, 4)
	Dual(a, b)
	ReadWrite(a, b)
}
`
		res := checkSource(t, src, borrowck.Options{})
		var badDualE003, badRefMutE003, okDiags int
		for _, d := range res.diags {
			switch d.FuncName {
			case "badDualMut":
				if d.Code == borrowck.ErrBorrowConflict {
					badDualE003++
				}
			case "badRefMut":
				if d.Code == borrowck.ErrBorrowConflict {
					badRefMutE003++
				}
			case "okDisjoint":
				okDiags++
			}
		}
		if badDualE003 == 0 {
			t.Errorf("expected E003 in badDualMut for Dual(buf, buf) with params=[mut,mut], got:%s", formatDiags(res))
		}
		if badRefMutE003 == 0 {
			t.Errorf("expected E003 in badRefMut for ReadWrite(buf, buf) with params=[ref,mut], got:%s", formatDiags(res))
		}
		if okDiags != 0 {
			t.Errorf("expected zero diagnostics in okDisjoint, got:%s", formatDiags(res))
		}
	})

	t.Run("CannotReturnBorrowOfConsumedOwnParam", func(t *testing.T) {
		srcBad := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badReturnOwnedParam(x own.Own[int]) own.Ref[int] {
	return x.Borrow()
}
`
		resBad := checkSource(t, srcBad, borrowck.Options{})
		assertHasCode(t, resBad, borrowck.ErrDanglingBorrow)

		srcOk := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func okReturnPtrParam(x *own.Own[int]) own.Ref[int] {
	return x.Borrow()
}
`
		resOk := checkSource(t, srcOk, borrowck.Options{})
		assertNoDiags(t, resOk)
	})

	t.Run("MethodValuePreservesConsumingReceiverContract", func(t *testing.T) {
		src := `package testpkg

import "os"

func badMethodValue(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	closeFile := f.Close
	_ = closeFile()
	_, _ = f.Stat()
	_ = closeFile()
	return nil
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		assertHasCode(t, res, borrowck.ErrUseAfterMove)
		assertHasCode(t, res, borrowck.ErrDoubleMove)
	})

	t.Run("DiscardedMustDropReturnIsLeaked", func(t *testing.T) {
		srcBlank := `package testpkg

import "os"

func badDiscardBlank(path string) error {
	_, err := os.Open(path)
	if err != nil {
		return err
	}
	return nil
}
`
		resBlank := checkSource(t, srcBlank, borrowck.Options{StrictDrops: true})
		assertHasCode(t, resBlank, borrowck.ErrMustDropLeak)

		srcBare := `package testpkg

import "os"

func badDiscardBare(path string) {
	_, _ = os.Open(path)
}
`
		resBare := checkSource(t, srcBare, borrowck.Options{StrictDrops: true})
		assertHasCode(t, resBare, borrowck.ErrMustDropLeak)
	})

	t.Run("CloneWithNilFnRejectedForRefBearingType", func(t *testing.T) {
		srcBad := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badNilCloneSlice() {
	x := own.New([]byte("abc"))
	r := x.Borrow()
	c := own.Clone(r, nil)
	_ = c
	_ = r
}
`
		resBad := checkSource(t, srcBad, borrowck.Options{})
		assertHasCode(t, resBad, borrowck.ErrShallowCopyAlias)

		srcOk := `package testpkg

import (
	"slices"
	"github.com/uhvesta/go-borrow/own"
)

func okClone() {
	x := own.New([]byte("abc"))
	r := x.Borrow()
	c := own.Clone(r, slices.Clone[[]byte])
	_ = c
	_ = r

	n := own.New(42)
	nc := own.Clone(n.Borrow(), nil)
	_ = nc
}
`
		resOk := checkSource(t, srcOk, borrowck.Options{})
		assertNoDiags(t, resOk)
	})

	t.Run("WithMutCallbackCannotReturnWritableSliceAlias", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badWithMutEscape() {
	x := own.New([]byte("hello"))
	m := x.BorrowMut()
	alias := own.WithMut(m, func(p *[]byte) []byte {
		return *p
	})
	r := x.Borrow()
	alias[0] = 'X'
	_ = r
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrShallowCopyAlias)
	})

	t.Run("CopyBuiltinMutatesSharedSlice", func(t *testing.T) {
		srcShared := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badCopyShared() {
	s := own.NewShared([]byte("hello"))
	copy(s.Deref(), []byte("X"))
}
`
		resShared := checkSource(t, srcShared, borrowck.Options{})
		assertHasCode(t, resShared, borrowck.ErrMutateWhileBorrowed)

		srcRef := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badCopyRef() {
	x := own.New([]byte("hello"))
	r := x.Borrow()
	copy(r.Deref(), []byte("X"))
}
`
		resRef := checkSource(t, srcRef, borrowck.Options{})
		assertHasCode(t, resRef, borrowck.ErrMutateWhileBorrowed)
	})

	t.Run("ReturnSameOwnerTwiceRejected", func(t *testing.T) {
		srcBad := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func dupOwn() (own.Own[int], own.Own[int]) {
	x := own.New(1)
	return x, x
}
`
		assertHasCode(t, checkSource(t, srcBad, borrowck.Options{}), borrowck.ErrDoubleMove)

		srcBadMut := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func dupMut(x *own.Own[int]) (own.Mut[int], own.Mut[int]) {
	m := x.BorrowMut()
	return m, m
}
`
		assertHasCode(t, checkSource(t, srcBadMut, borrowck.Options{}), borrowck.ErrDoubleMove)

		srcOk := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func distinctOwners() (own.Own[int], own.Own[int]) {
	x := own.New(1)
	y := own.New(2)
	return x, y
}
`
		assertNoDiags(t, checkSource(t, srcOk, borrowck.Options{}))
	})

	t.Run("ScopedCallbacksCannotLeakOrMutateInput", func(t *testing.T) {
		srcLeak := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badLeakFromWithMutDo() {
	x := own.New(1)
	var saved *int
	own.WithMutDo(x.BorrowMut(), func(p *int) {
		saved = p
	})
	r := x.Borrow()
	*saved = 2
	_ = r.Deref()
}
`
		assertHasCode(t, checkSource(t, srcLeak, borrowck.Options{}), borrowck.ErrRawPointerEscape)

		srcMutFieldProj := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type Pair struct {
	A int
	B int
}

func badMutateInBorrowField() {
	x := own.New(Pair{A: 1, B: 2})
	r := own.BorrowField(x.Borrow(), func(p *Pair) *int {
		p.B = 3
		return &p.A
	})
	_ = r.Deref()
}
`
		assertHasCode(t, checkSource(t, srcMutFieldProj, borrowck.Options{}), borrowck.ErrMutateWhileBorrowed)

		srcOk := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type Pair struct {
	A int
	B int
}

func okScopedCallbacks() {
	x := own.New(Pair{A: 1, B: 2})
	own.WithMutDo(x.BorrowMut(), func(p *Pair) {
		p.A = 10
	})
	r := own.BorrowField(x.Borrow(), func(p *Pair) *int {
		return &p.A
	})
	_ = r.Deref()
}
`
		assertNoDiags(t, checkSource(t, srcOk, borrowck.Options{}))
	})

	t.Run("BindingSchemaReturnPreservesArgExclusivity", func(t *testing.T) {
		src := `package testpkg

//borrow:params=mut,ref returns=ref:param:0
func First(dst, src []byte) []byte {
	return dst
}

func badBoundResult() {
	buf := make([]byte, 4)
	out := First(buf, buf)
	_ = out
}

func okBoundResult() {
	a := make([]byte, 4)
	b := make([]byte, 4)
	out := First(a, b)
	_ = out
}
`
		res := checkSource(t, src, borrowck.Options{})
		var badE003, okDiags int
		for _, d := range res.diags {
			switch d.FuncName {
			case "badBoundResult":
				if d.Code == borrowck.ErrBorrowConflict {
					badE003++
				}
			case "okBoundResult":
				okDiags++
			}
		}
		if badE003 == 0 {
			t.Errorf("expected E003 in badBoundResult for out := First(buf, buf), got:%s", formatDiags(res))
		}
		if okDiags != 0 {
			t.Errorf("expected zero diagnostics in okBoundResult, got:%s", formatDiags(res))
		}
	})

	t.Run("NewSharedInvalidatesPreexistingWritableAlias", func(t *testing.T) {
		srcMapAlias := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badMapAlias() {
	m := map[string]int{"a": 1}
	old := m
	s := own.NewShared(m)
	old["a"] = 2
	_ = s.Deref()["a"]
}
`
		assertHasCode(t, checkSource(t, srcMapAlias, borrowck.Options{}), borrowck.ErrUseAfterMove)

		srcSliceAlias := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badSliceAlias() {
	sl := []byte("hello")
	sub := sl[:]
	s := own.NewShared(sl)
	sub[0] = 'X'
	_ = s
}
`
		assertHasCode(t, checkSource(t, srcSliceAlias, borrowck.Options{}), borrowck.ErrUseAfterMove)

		srcOkBefore := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func okMutateBeforeNewShared() {
	m := map[string]int{"a": 1}
	old := m
	old["a"] = 2
	s := own.NewShared(m)
	_ = s
}
`
		assertNoDiags(t, checkSource(t, srcOkBefore, borrowck.Options{}))
	})

	t.Run("StoredBorrowsAndEscapingSchemaParamsRetainOwnerLoan", func(t *testing.T) {
		srcAppend := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badAppendBorrow() {
	x := own.New(1)
	var rs []own.Ref[int]
	rs = append(rs, x.Borrow())
	x.Set(2)
	_ = rs[0].Deref()
}
`
		assertHasCode(t, checkSource(t, srcAppend, borrowck.Options{}), borrowck.ErrMutateWhileBorrowed)

		srcIndexAssign := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badIndexStoreBorrow() {
	x := own.New(1)
	rs := make([]own.Ref[int], 1)
	rs[0] = x.Borrow()
	x.Set(2)
	_ = rs[0].Deref()
}
`
		assertHasCode(t, checkSource(t, srcIndexAssign, borrowck.Options{}), borrowck.ErrMutateWhileBorrowed)

		// Schema parameter marked escapes = true must reject borrowed references / keep loan live.
		schemaPath := filepath.Join(t.TempDir(), "retain.borrow.toml")
		if err := os.WriteFile(schemaPath, []byte(`version = "1"

[packages."testpkg".functions.RetainRef]
params = [{ mode = "ref", escapes = true }]
`), 0o644); err != nil {
			t.Fatal(err)
		}
		srcEscapes := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func RetainRef(r own.Ref[int]) {}

func badEscapingParam() {
	x := own.New(1)
	RetainRef(x.Borrow())
	x.Set(2)
}
`
		resEscapes := checkSource(t, srcEscapes, borrowck.Options{}, schemaPath)
		foundEsc := false
		for _, d := range resEscapes.diags {
			if d.Code == borrowck.ErrGoroutineBorrowEscape || d.Code == borrowck.ErrMutateWhileBorrowed {
				foundEsc = true
			}
		}
		if !foundEsc {
			t.Errorf("expected E009 or E004 for escaping schema param RetainRef(x.Borrow()), got:%s", formatDiags(resEscapes))
		}
	})

	t.Run("DeferredDropInvalidatesReturnedResource", func(t *testing.T) {
		srcBad := `package testpkg

import "os"

func badDeferReturn(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f, nil
}
`
		assertHasCode(t, checkSource(t, srcBad, borrowck.Options{StrictDrops: true}), borrowck.ErrUseAfterMove)

		srcOk := `package testpkg

import "os"

func okReturnWithoutDefer(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}
`
		assertNoDiags(t, checkSource(t, srcOk, borrowck.Options{StrictDrops: true}))
	})

	t.Run("PassingOwnerAsAnyMovesOwner", func(t *testing.T) {
		srcBad := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func consumeAny(v any) {
	if o, ok := v.(own.Own[int]); ok {
		o.Drop()
	}
}

func badPassAsAny() int {
	x := own.New(42)
	consumeAny(x)
	return x.Get()
}
`
		assertHasCode(t, checkSource(t, srcBad, borrowck.Options{}), borrowck.ErrUseAfterMove)
	})

	t.Run("ParallelSwapOfOwnersIsValid", func(t *testing.T) {
		srcOk := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func okSwap() int {
	a := own.New(1)
	b := own.New(2)
	a, b = b, a
	return a.Get() + b.Get()
}
`
		assertNoDiags(t, checkSource(t, srcOk, borrowck.Options{}))

		srcBadDup := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badDupAssign() int {
	a := own.New(1)
	b := own.New(2)
	a, b = a, a
	return a.Get() + b.Get()
}
`
		assertHasCode(t, checkSource(t, srcBadDup, borrowck.Options{}), borrowck.ErrDoubleMove)
	})

	t.Run("RedTeamA_Round1_ReborrowAndNonMoveCopyChecks", func(t *testing.T) {
		srcDualReborrow := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func dualReborrow() {
	x := own.New(42)
	m := x.BorrowMut()
	r := m.AsRef()
	m2 := m.ReborrowMut()
	m2.Set(99)
	_ = r.Deref()
}
`
		assertHasCode(t, checkSource(t, srcDualReborrow, borrowck.Options{}), borrowck.ErrBorrowConflict)

		srcMovedReborrow := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func danglingAfterMovedReborrow() own.Mut[int] {
	x := own.New(42)
	m1 := x.BorrowMut()
	m2 := m1
	_ = m2
	return m1.ReborrowMut()
}
`
		assertHasCode(t, checkSource(t, srcMovedReborrow, borrowck.Options{}), borrowck.ErrUseAfterMove)

		srcCopyWhileMutBorrowed := `package testpkg

func copyWhileMut() int {
	x := 1
	p := &x
	y := x
	*p = 99
	return y
}
`
		assertHasCode(t, checkSource(t, srcCopyWhileMutBorrowed, borrowck.Options{}), borrowck.ErrReadWhileMutBorrowed)
	})

	t.Run("RedTeamA_Round1_ConversionsAssertionsCommaOkAndRange", func(t *testing.T) {
		srcConv := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func convBypass() own.Ref[int] {
	x := own.New(42)
	r := own.Ref[int](x.Borrow())
	x.Set(99)
	return r
}
`
		resConv := checkSource(t, srcConv, borrowck.Options{})
		assertHasCode(t, resConv, borrowck.ErrMutateWhileBorrowed)
		assertHasCode(t, resConv, borrowck.ErrDanglingBorrow)

		srcAny := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func anyBypass() {
	x := own.New(42)
	r := x.Borrow()
	a := any(r)
	go func() { _ = a.(own.Ref[int]).Deref() }()
	x.Set(99)
}
`
		assertHasCode(t, checkSource(t, srcAny, borrowck.Options{}), borrowck.ErrGoroutineBorrowEscape)

		srcCommaOk := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func commaOkBypass() own.Ref[int] {
	x := own.New(42)
	m := map[int]own.Ref[int]{0: x.Borrow()}
	r, _ := m[0]
	x.Set(99)
	return r
}
`
		resCommaOk := checkSource(t, srcCommaOk, borrowck.Options{})
		assertHasCode(t, resCommaOk, borrowck.ErrMutateWhileBorrowed)
		assertHasCode(t, resCommaOk, borrowck.ErrDanglingBorrow)

		srcRange := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func rangeBypass() own.Ref[int] {
	x := own.New(42)
	refs := []own.Ref[int]{x.Borrow()}
	var out own.Ref[int]
	for _, r := range refs {
		out = r
	}
	x.Set(99)
	return out
}
`
		resRange := checkSource(t, srcRange, borrowck.Options{})
		assertHasCode(t, resRange, borrowck.ErrMutateWhileBorrowed)
		assertHasCode(t, resRange, borrowck.ErrDanglingBorrow)
	})

	t.Run("RedTeamA_Round1_MethodExpressions", func(t *testing.T) {
		srcBad := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func methodExprBypasses() own.Mut[int] {
	x := own.New(42)
	m1 := (*own.Own[int]).BorrowMut(&x)
	m2 := (*own.Own[int]).BorrowMut(&x)
	m1.Set(1)
	m2.Set(2)
	p := (own.Mut[int]).Ptr(m1)
	_ = p

	y := own.New([]int{1, 2})
	sl := (*own.Own[[]int]).Get(&y)
	_ = sl
	(*own.Own[[]int]).Drop(&y)
	_ = y.Get()

	return m1
}
`
		resBad := checkSource(t, srcBad, borrowck.Options{})
		assertHasCode(t, resBad, borrowck.ErrBorrowConflict)
		assertHasCode(t, resBad, borrowck.ErrRawPointerEscape)
		assertHasCode(t, resBad, borrowck.ErrShallowCopyAlias)
		assertHasCode(t, resBad, borrowck.ErrUseAfterMove)
		assertHasCode(t, resBad, borrowck.ErrDanglingBorrow)

		srcOkDefer := `package testpkg

import "os"

func okDeferMethodExpr() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	defer (*os.File).Close(f)
	_, _ = f.Read(make([]byte, 1))
}
`
		assertNoDiags(t, checkSource(t, srcOkDefer, borrowck.Options{StrictDrops: true}))
	})

	t.Run("RedTeamA_Round1_NestedContainersMustDropAndMapKeys", func(t *testing.T) {
		srcNested := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type Holder struct{ Refs []own.Ref[int] }

func nestedContainerBypass() Holder {
	x := own.New(42)
	h := Holder{Refs: []own.Ref[int]{x.Borrow()}}
	x.Set(99)
	return h
}
`
		resNested := checkSource(t, srcNested, borrowck.Options{})
		assertHasCode(t, resNested, borrowck.ErrMutateWhileBorrowed)
		assertHasCode(t, resNested, borrowck.ErrDanglingBorrow)

		srcBoxLeak := `package testpkg

import "os"

type FileBox struct{ F *os.File }

func leakViaStruct() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	b := FileBox{F: f}
	_ = b
}
`
		assertHasCode(t, checkSource(t, srcBoxLeak, borrowck.Options{StrictDrops: true}), borrowck.ErrMustDropLeak)

		srcMapKey := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func mapKeyBypass() map[own.Ref[int]]int {
	x := own.New(42)
	r := x.Borrow()
	return map[own.Ref[int]]int{r: 1}
}
`
		assertHasCode(t, checkSource(t, srcMapKey, borrowck.Options{}), borrowck.ErrDanglingBorrow)
	})

	t.Run("RedTeamA_Round1_ClosuresAndMethodValueEscapes", func(t *testing.T) {
		srcClosure := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func closureSoundnessBreak() {
	x := own.New(42)
	dropIt := func() { x.Drop() }
	mutate := func() { x.Set(99) }

	r := x.Borrow()
	mutate()
	dropIt()
	dropIt()
	_ = r.Deref()
	_ = x.Get()
}
`
		resClosure := checkSource(t, srcClosure, borrowck.Options{})
		assertHasCode(t, resClosure, borrowck.ErrMutateWhileBorrowed)
		assertHasCode(t, resClosure, borrowck.ErrDoubleMove)
		assertHasCode(t, resClosure, borrowck.ErrUseAfterMove)

		srcGoClosure := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func closureGoRace() {
	x := own.New(42)
	fn := func() { x.Set(99) }
	go fn()
	x.Set(100)
}
`
		assertHasCode(t, checkSource(t, srcGoClosure, borrowck.Options{}), borrowck.ErrGoroutineBorrowEscape)

		srcMethodValEsc := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func methodValEscape() func() int {
	x := own.New(42)
	r := x.Borrow()
	f := r.Deref
	go f()
	return f
}
`
		resMV := checkSource(t, srcMethodValEsc, borrowck.Options{})
		assertHasCode(t, resMV, borrowck.ErrGoroutineBorrowEscape)
		assertHasCode(t, resMV, borrowck.ErrDanglingBorrow)
	})

	t.Run("RedTeamA_Round1_ErrGuardsDeferAndSpawnLifecycle", func(t *testing.T) {
		srcLeak := `package testpkg

import "os"

func missedFileLeak(buf []byte) error {
	f, err := os.Open("a")
	if err != nil {
		return err
	}
	_, err = f.Write(buf)
	if err != nil {
		return err
	}
	return f.Close()
}
`
		assertHasCode(t, checkSource(t, srcLeak, borrowck.Options{StrictDrops: true}), borrowck.ErrMustDropLeak)

		srcValidErrReuse := `package testpkg

import "os"

func doOtherWork() error { return nil }

func validCloseThenErrCheck() error {
	f, err := os.Open("a")
	if err != nil {
		return err
	}
	_ = f.Close()
	err = doOtherWork()
	if err != nil {
		return err
	}
	return nil
}
`
		assertNoDiags(t, checkSource(t, srcValidErrReuse, borrowck.Options{StrictDrops: true}))

		srcDeferMove := `package testpkg

import "os"

func deferDoubleClose() (*os.File, error) {
	f, err := os.Open("a")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	g := f
	return g, nil
}
`
		assertHasCode(t, checkSource(t, srcDeferMove, borrowck.Options{StrictDrops: true}), borrowck.ErrUseAfterMove)

		srcDeferExplicit := `package testpkg

import "os"

func deferExplicitDoubleClose() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Close()
}
`
		assertHasCode(t, checkSource(t, srcDeferExplicit, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		srcSpawnDropped := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func spawnMoved() {
	x := own.New(42)
	x.Drop()
	go func() { _ = x.Get() }()
}
`
		assertHasCode(t, checkSource(t, srcSpawnDropped, borrowck.Options{}), borrowck.ErrUseAfterMove)

		srcSpawnDeferred := `package testpkg

import "os"

func spawnDeferredClose() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	defer f.Close()
	go func() { _, _ = f.Read(make([]byte, 8)) }()
}
`
		assertHasCode(t, checkSource(t, srcSpawnDeferred, borrowck.Options{StrictDrops: true}), borrowck.ErrGoroutineBorrowEscape)

		srcValidSpawnTransfer := `package testpkg

import "os"

func validSpawnTransfer() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	go func() { defer f.Close() }()
}
`
		assertNoDiags(t, checkSource(t, srcValidSpawnTransfer, borrowck.Options{StrictDrops: true}))

		srcDeferClosureArg := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func deferClosureArg() {
	x := own.New(42)
	defer func(y own.Own[int]) { y.Drop() }(x)
	_ = x.Get()
}
`
		assertHasCode(t, checkSource(t, srcDeferClosureArg, borrowck.Options{}), borrowck.ErrUseAfterMove)
	})

	t.Run("RedTeamA_Round1_ScopedCallbacksGlobalsAndRangeShallowCopy", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

var globalPtr *int
var globalSlice []int

func savePtr(p *int) { globalPtr = p }
func stealAndMutate(p *int) int { *p = 999; globalPtr = p; return *p }

func badNamedCallback() {
	x := own.New(42)
	_ = own.With(x.Borrow(), stealAndMutate)
}

func badVarAliasAndHelperCall() {
	x := own.New(42)
	own.WithMutDo(x.BorrowMut(), func(p *int) {
		var q = p
		globalPtr = q
		savePtr(p)
	})
}

func badSliceDerefInWith() {
	slOwn := own.New([]int{1, 2})
	_ = own.With(slOwn.Borrow(), func(p *[]int) int {
		s := (*p)[:]
		s[0] = 99
		return 0
	})
}

func badGlobalEscapesAndRangeShared() {
	x := own.New(42)
	m := x.BorrowMut()
	globalPtr = m.Ptr()

	slOwn := own.New([]int{1, 2})
	globalSlice = slOwn.Get()

	sh := own.NewShared([][]int{{1, 2}})
	for _, elem := range sh.Deref() {
		elem[0] = 99
	}
}
`
		res := checkSource(t, src, borrowck.Options{})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["badNamedCallback"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 in badNamedCallback, got:%s", formatDiags(res))
		}
		if byFn["badVarAliasAndHelperCall$closure1"][borrowck.ErrRawPointerEscape] < 2 {
			t.Errorf("expected >=2 E011 in badVarAliasAndHelperCall$closure1, got:%s", formatDiags(res))
		}
		if byFn["badSliceDerefInWith$closure1"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in badSliceDerefInWith$closure1, got:%s", formatDiags(res))
		}
		if byFn["badGlobalEscapesAndRangeShared"][borrowck.ErrRawPointerEscape] == 0 ||
			byFn["badGlobalEscapesAndRangeShared"][borrowck.ErrShallowCopyAlias] < 2 {
			t.Errorf("expected E011 and >=2 E010 in badGlobalEscapesAndRangeShared, got:%s", formatDiags(res))
		}
	})

	t.Run("RedTeamA_Round2_ContainerGranularityAndOwnFromSlice", func(t *testing.T) {
		srcValid := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type View struct {
	R     own.Ref[int]
	Label string
}

func validStructRefField() string {
	x := own.New(1)
	v := View{R: x.Borrow(), Label: "a"}
	v.Label = "b"
	lbl := v.Label
	_ = v.R.Deref()
	return lbl
}

func validSliceOfRefs() {
	x := own.New(1)
	rs := make([]own.Ref[int], 1)
	rs[0] = x.Borrow()
	_ = rs[0].Deref()
}

type Tagged struct {
	Owner own.Own[int]
	ID    int
}

func validCopyFieldOfOwnedStruct() int {
	t := Tagged{Owner: own.New(1), ID: 42}
	a := t.ID
	b := t.ID
	_ = t.Owner.Get()
	return a + b
}

func validSelfReborrow() int {
	x := own.New(1)
	m := x.BorrowMut()
	m = m.ReborrowMut()
	m.Set(2)
	return m.Deref()
}
`
		assertNoDiags(t, checkSource(t, srcValid, borrowck.Options{}))

		srcDupOwn := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func badDupOwnFromSlice() {
	xs := []own.Own[int]{own.New(1)}
	a := xs[0]
	b := xs[0]
	_ = a.Get() + b.Get()
}
`
		assertHasCode(t, checkSource(t, srcDupOwn, borrowck.Options{}), borrowck.ErrDoubleMove)
	})

	t.Run("RedTeamA_Round2_GlobalAndNonLocalShallowCopyAndWithReturn", func(t *testing.T) {
		src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

var globalRef own.Ref[int]
var globalFn func() int

func badGlobalBorrowEscape() {
	x := own.New(42)
	globalRef = x.Borrow()
	r := x.Borrow()
	globalFn = func() int { return r.Deref() }
	x.Drop()
}

type DataBox struct {
	Data []int
	Ptr  *int
}

func mutateSlice(s []int) { s[0] = 1 }
func mutatePtr(p *int)    { *p = 999 }

func badNonLocalShallowAndWithReturn() {
	sh := own.NewShared([]int{1, 2, 3})
	b := DataBox{Data: sh.Deref()}
	_ = b
	mutateSlice(sh.Deref())

	x := own.New(42)
	r := x.Borrow()
	mutatePtr(own.With(r, func(p *int) *int { return p }))
}
`
		res := checkSource(t, src, borrowck.Options{})
		assertHasCode(t, res, borrowck.ErrDanglingBorrow)
		assertHasCode(t, res, borrowck.ErrShallowCopyAlias)
		assertHasCode(t, res, borrowck.ErrRawPointerEscape)
	})

	t.Run("RedTeamA_Round2_ClosuresIIFEBranchNestedBoundArgAndConditionalDrop", func(t *testing.T) {
		src := `package testpkg

import (
	"os"

	"github.com/uhvesta/go-borrow/own"
)

func invoke(f func()) { f() }

func badIIFE() {
	x := own.New(1)
	r := x.Borrow()
	func() { x.Set(99); x.Drop() }()
	_ = r.Deref()
}

func badBranchClosure(cond bool) {
	y := own.New(1)
	var fn func()
	if cond {
		fn = func() { y.Drop() }
	} else {
		fn = func() {}
	}
	fn()
	_ = y.Get()
}

func badNestedClosureSpawn() {
	z := own.New(1)
	f1 := func() { z.Set(99) }
	f2 := func() { f1() }
	go f2()
	z.Set(100)
}

func badBoundMethodArg() {
	w := own.New(1)
	rw := w.Borrow()
	invoke(w.Drop)
	_ = rw.Deref()
}

func badConditionalDropClosure(cond bool) {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	maybeClose := func() {
		if cond {
			_ = f.Close()
		}
	}
	maybeClose()
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["badIIFE"][borrowck.ErrMoveWhileBorrowed] == 0 && byFn["badIIFE"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected borrow violation in badIIFE, got:%s", formatDiags(res))
		}
		if byFn["badBranchClosure"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in badBranchClosure, got:%s", formatDiags(res))
		}
		if byFn["badNestedClosureSpawn"][borrowck.ErrGoroutineBorrowEscape] == 0 {
			t.Errorf("expected E009 in badNestedClosureSpawn, got:%s", formatDiags(res))
		}
		if byFn["badBoundMethodArg"][borrowck.ErrMoveWhileBorrowed] == 0 {
			t.Errorf("expected E006 in badBoundMethodArg, got:%s", formatDiags(res))
		}
		if byFn["badConditionalDropClosure"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badConditionalDropClosure, got:%s", formatDiags(res))
		}
	})

	t.Run("RedTeamA_Round2_ScopedStructEscapeBorrowFieldGotoSelectAnyAndNewShared", func(t *testing.T) {
		src := `package testpkg

import (
	"os"

	"github.com/uhvesta/go-borrow/own"
)

func evilProj(p *int) *int { *p = 999; return p }

func badScopedStructAndBorrowField() {
	x := own.New(42)
	r := x.Borrow()
	var leaked *int
	own.With(r, func(p *int) int {
		var box struct{ ptr *int }
		box.ptr = p
		leaked = box.ptr
		return 0
	})
	_ = leaked
	r2 := own.BorrowField(x.Borrow(), evilProj)
	_ = r2.Deref()
}

func consumeOwn(x own.Own[int]) { x.Drop() }

func badGotoDoubleMove() {
	x := own.New(1)
	i := 0
again:
	consumeOwn(x)
	i++
	if i < 2 {
		goto again
	}
}

func badGotoLeak(cond bool) {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	if cond {
		goto done
	}
	_ = f.Close()
done:
}

func badNewSharedAliases() {
	s := []int{1, 2, 3}
	sh1 := own.NewShared(s[:])
	s[0] = 999
	_ = sh1

	v := 1
	sh2 := own.NewShared(&v)
	v = 999
	_ = sh2

	s2 := []int{1, 2, 3}
	box := struct{ d []int }{d: s2}
	sh3 := own.NewShared(s2)
	box.d[0] = 999
	_ = sh3
}

func idAny(v any) any { return v }

func badViaAny() own.Ref[int] {
	x := own.New(1)
	m := x.BorrowMut()
	m2 := idAny(m).(own.Mut[int])
	m.Set(2)
	m2.Set(3)
	r := x.Borrow()
	return idAny(r).(own.Ref[int])
}

func badSelectEvalOrder(ch1 chan int, ch2 chan struct{}) {
	x := own.New(42)
	select {
	case ch1 <- x.IntoInner():
	case <-ch2:
		_ = x.Get()
	}
}

type Buf struct{ data []int }

func (b Buf) Poison() { b.data[0] = 999 }

type Counter struct{ n int }

func (c *Counter) Inc() { c.n++ }

//borrow:params=ref returns=ref:param:0
func borrowCounter(c *Counter) *Counter { return c }

func badMethodExprAndValueRecvInWith() {
	x := own.New(Buf{data: []int{1, 2}})
	own.With(x.Borrow(), func(p *Buf) int { p.Poison(); return 0 })

	c := Counter{}
	ref := borrowCounter(&c)
	(*Counter).Inc(ref)
}
`
		res := checkSource(t, src, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["badScopedStructAndBorrowField$closure1"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 in badScopedStructAndBorrowField$closure1, got:%s", formatDiags(res))
		}
		if byFn["badScopedStructAndBorrowField"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 for named BorrowField proj, got:%s", formatDiags(res))
		}
		if byFn["badGotoDoubleMove"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in badGotoDoubleMove, got:%s", formatDiags(res))
		}
		if byFn["badGotoLeak"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badGotoLeak, got:%s", formatDiags(res))
		}
		if byFn["badNewSharedAliases"][borrowck.ErrUseAfterMove] < 2 ||
			byFn["badNewSharedAliases"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected >=2 E001 and >=1 E004 in badNewSharedAliases, got:%s", formatDiags(res))
		}
		if byFn["badViaAny"][borrowck.ErrUseAfterMove] == 0 || byFn["badViaAny"][borrowck.ErrDanglingBorrow] == 0 {
			t.Errorf("expected E001 and E007 in badViaAny, got:%s", formatDiags(res))
		}
		if byFn["badSelectEvalOrder"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in badSelectEvalOrder, got:%s", formatDiags(res))
		}
		if byFn["badMethodExprAndValueRecvInWith$closure1"][borrowck.ErrMutateWhileBorrowed] == 0 ||
			byFn["badMethodExprAndValueRecvInWith"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in both value-recv-in-With and user method-expr, got:%s", formatDiags(res))
		}
	})

	t.Run("RedTeamA_Round2_DeferClosureAndIdiomaticStrictDrops", func(t *testing.T) {
		srcValid := `package testpkg

import "os"

func validDeferClosureVar() error {
	f, err := os.Open("a")
	if err != nil {
		return err
	}
	cleanup := func() { _ = f.Close() }
	defer cleanup()
	_, err = f.Read(make([]byte, 8))
	return err
}

func validNamedErrReturn(p string) (f *os.File, err error) {
	f, err = os.Open(p)
	if err != nil {
		return
	}
	return
}

func validIfErrNil(p string) {
	if f, err := os.Open(p); err == nil {
		defer f.Close()
	}
}

func validResetNilAfterClose(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	_ = f.Close()
	f = nil
	return nil
}

type FileBox struct{ F *os.File }

func validCloseStructField(p string) {
	f, err := os.Open(p)
	if err != nil {
		return
	}
	b := FileBox{F: f}
	_ = b.F.Close()
}
`
		assertNoDiags(t, checkSource(t, srcValid, borrowck.Options{StrictDrops: true}))

		srcBad := `package testpkg

import "os"

func badDeferClosureReassign() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	f, err = os.Open("b")
	if err != nil {
		return
	}
	_ = f.Close()
}

type TwoFiles struct {
	F1 *os.File
	F2 *os.File
}

func badTwoFilesPartialDefer() {
	f1, err := os.Open("a")
	if err != nil {
		return
	}
	f2, err := os.Open("b")
	if err != nil {
		_ = f1.Close()
		return
	}
	tf := TwoFiles{F1: f1, F2: f2}
	defer tf.F1.Close()
}
`
		res := checkSource(t, srcBad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["badDeferClosureReassign"][borrowck.ErrMustDropLeak] == 0 ||
			byFn["badDeferClosureReassign"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E008 + E002 in badDeferClosureReassign, got:%s", formatDiags(res))
		}
		if byFn["badTwoFilesPartialDefer"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badTwoFilesPartialDefer, got:%s", formatDiags(res))
		}
	})

	t.Run("BodyContractEnforcementOwnNewAliasesGenericsControlFlowAndWrappers", func(t *testing.T) {
		srcBad := `package testpkg

import (
	"bufio"
	"os"

	"github.com/uhvesta/go-borrow/own"
)

//borrow:params=ref
func badReadOnlyWrites(n *int) {
	*n = 42
}

//borrow:params=move
func badForgetMovedFile(f *os.File) {
}

func badOwnNewLeavesSliceWritable() int {
	s := []int{1, 2, 3}
	o := own.New(s)
	r := o.Borrow()
	s[0] = 2
	return r.Deref()[0]
}

func badOwnNewPreExistingAlias() {
	s := []int{1, 2, 3}
	old := s
	o := own.New(s)
	old[0] = 99
	_ = o
}

func dup[T any](x T) (T, T) { return x, x }
func wrapDup[U any](u U) (U, U) { return dup(u) }
func discardGeneric[T any](x T) {}

func badGenericDupAndDiscard() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	a, b := dup(f)
	_ = a.Close()
	_ = b.Close()

	f2, err := os.Open("b")
	if err != nil {
		return
	}
	c, d := wrapDup(f2)
	_ = c.Close()
	_ = d.Close()

	f3, err := os.Open("c")
	if err != nil {
		return
	}
	discardGeneric(f3)
}

func badSelectDefaultLeak(ch chan *os.File) {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	select {
	case ch <- f:
	default:
	}
}

func badShortCircuitLeak(cond bool) {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	_ = cond && f.Close() == nil
}

func badBufioReaderOutlivesFile() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	r := bufio.NewReader(f)
	_ = f.Close()
	_, _ = r.ReadString('\n')
}

func badIndexSideEffect(s []int) int {
	x := own.New(0)
	v := s[x.IntoInner()]
	return v + x.Get()
}

func badForwardGotoHidesUse() int {
	x := own.New(1)
	goto done
done:
	x.Drop()
	return x.Get()
}

func ignoreCallback(fn func() error) {}

func badIgnoreCloseCallback() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	ignoreCallback(f.Close)
}
`
		res := checkSource(t, srcBad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["badReadOnlyWrites"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in badReadOnlyWrites, got:%s", formatDiags(res))
		}
		if byFn["badForgetMovedFile"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badForgetMovedFile, got:%s", formatDiags(res))
		}
		if byFn["badOwnNewLeavesSliceWritable"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in badOwnNewLeavesSliceWritable, got:%s", formatDiags(res))
		}
		if byFn["badOwnNewPreExistingAlias"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in badOwnNewPreExistingAlias, got:%s", formatDiags(res))
		}
		if byFn["badGenericDupAndDiscard"][borrowck.ErrDoubleMove] < 2 ||
			byFn["badGenericDupAndDiscard"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected >=2 E002 (dup + wrapDup) and E008 (discardGeneric) in badGenericDupAndDiscard, got:%s", formatDiags(res))
		}
		if byFn["badSelectDefaultLeak"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badSelectDefaultLeak, got:%s", formatDiags(res))
		}
		if byFn["badShortCircuitLeak"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badShortCircuitLeak, got:%s", formatDiags(res))
		}
		if byFn["badBufioReaderOutlivesFile"][borrowck.ErrMoveWhileBorrowed] == 0 {
			t.Errorf("expected E006 in badBufioReaderOutlivesFile, got:%s", formatDiags(res))
		}
		if byFn["badIndexSideEffect"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in badIndexSideEffect, got:%s", formatDiags(res))
		}
		if byFn["badForwardGotoHidesUse"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in badForwardGotoHidesUse, got:%s", formatDiags(res))
		}
		if byFn["badIgnoreCloseCallback"][borrowck.ErrMustDropLeak] == 0 {
			t.Errorf("expected E008 in badIgnoreCloseCallback, got:%s", formatDiags(res))
		}

		// Valid counterparts must produce zero diagnostics.
		srcValid := `package testpkg

import (
	"bufio"
	"os"
)

func idGen[T any](x T) T           { return x }
func dupCopy[T any](x T) (T, T)    { return x, x }
func swapGen[T any](a, b T) (T, T) { return b, a }

//borrow:params=ref
func validReadOnly(n *int) int { return *n }

//borrow:params=move
func validConsumeFile(f *os.File) { _ = f.Close() }

func validGenericCopyAndLinearMove() (int, int) {
	a, b := dupCopy(42)
	f, err := os.Open("a")
	if err != nil {
		return a, b
	}
	f2 := idGen(f)
	_ = f2.Close()

	f3, err := os.Open("b")
	if err != nil {
		return a, b
	}
	f4, err := os.Open("c")
	if err != nil {
		_ = f3.Close()
		return a, b
	}
	x, y := swapGen(f3, f4)
	_ = x.Close()
	_ = y.Close()
	return a, b
}

func validSelectCloseOnDefault(ch chan *os.File) {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	select {
	case ch <- f:
	default:
		_ = f.Close()
	}
}

func validBufioReaderNLL() {
	f, err := os.Open("a")
	if err != nil {
		return
	}
	r := bufio.NewReader(f)
	_, _ = r.ReadString('\n')
	_ = f.Close()
}
`
		assertNoDiags(t, checkSource(t, srcValid, borrowck.Options{StrictDrops: true}))
	})

	t.Run("OwnMutexAndRWMutexAndRawPtrGoroutineRaces", func(t *testing.T) {
		srcValid := `package testpkg

import (
	"sync"

	"github.com/uhvesta/go-borrow/own"
)

type Counter struct {
	n int
}

func incCounter(g own.Mut[Counter]) {
	own.WithMutDo(g, func(c *Counter) {
		c.n++
	})
}

func validMutexAcrossGoroutines() int {
	m := own.NewMutex(Counter{n: 0})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		h := m.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.WithLock(func(g own.Mut[Counter]) {
				incCounter(g)
			})
		}()
	}
	wg.Wait()
	return own.WithLock(m, func(g own.Mut[Counter]) int {
		return g.Deref().n
	})
}

func validRWMutexAcrossGoroutines() int {
	rw := own.NewRWMutex(map[string]int{"hits": 0})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		w := rw.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.WithLock(func(g own.Mut[map[string]int]) {
				own.WithMutDo(g, func(mp *map[string]int) {
					(*mp)["hits"]++
				})
			})
		}()
		r := rw.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.WithRLock(func(g own.Ref[map[string]int]) {
				_ = own.With(g, func(mp *map[string]int) int {
					return (*mp)["hits"]
				})
			})
		}()
	}
	wg.Wait()
	return own.WithRLock(rw, func(g own.Ref[map[string]int]) int {
		return own.With(g, func(mp *map[string]int) int { return (*mp)["hits"] })
	})
}

func validTopLevelLockCallback() {
	m := own.NewMutex(Counter{})
	m.WithLock(incCounter)
}
`
		assertNoDiags(t, checkSource(t, srcValid, borrowck.Options{StrictDrops: true}))

		srcBad := `package testpkg

import (
	"sync"

	"github.com/uhvesta/go-borrow/own"
)

type RawCounter struct {
	mu sync.Mutex
	n  int
}

func badUnlockedGoroutineRace() {
	c := &RawCounter{}
	go func() {
		c.n++
	}()
	c.n++
}

func badLoopGoroutineRace() {
	c := &RawCounter{}
	for i := 0; i < 4; i++ {
		go func() {
			c.n++
		}()
	}
}

func badMutexGuardEscape() {
	m := own.NewMutex(1)
	var leaked own.Mut[int]
	m.WithLock(func(g own.Mut[int]) {
		leaked = g
	})
	leaked.Set(99)
}

func badMutexReborrowEscape() {
	m := own.NewMutex(1)
	var leaked own.Ref[int]
	m.WithLock(func(g own.Mut[int]) {
		leaked = g.AsRef()
	})
	_ = leaked.Deref()
}

func badMutexReturnGuard() own.Mut[int] {
	m := own.NewMutex(1)
	return own.WithLock(m, func(g own.Mut[int]) own.Mut[int] {
		return g
	})
}

func badRWMutexWriteInRLock() {
	rw := own.NewRWMutex([]int{1, 2})
	rw.WithRLock(func(g own.Ref[[]int]) {
		g.Deref()[0] = 99
	})
}

func badMutexPreExistingAlias() {
	s := []int{1, 2}
	old := s
	m := own.NewMutex(s)
	s[0] = 9
	old[1] = 8
	_ = m
}

func badMutexWrapBorrow() {
	x := own.New(42)
	r := x.Borrow()
	_ = own.NewMutex(r)
}

func badMutexReentrantDeadlock() {
	m := own.NewMutex(1)
	m.WithLock(func(g own.Mut[int]) {
		m.WithLock(func(g2 own.Mut[int]) {
			g2.Set(2)
		})
	})
}
`
		res := checkSource(t, srcBad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["badUnlockedGoroutineRace"][borrowck.ErrGoroutineBorrowEscape] == 0 {
			t.Errorf("expected E009 in badUnlockedGoroutineRace, got:%s", formatDiags(res))
		}
		if byFn["badLoopGoroutineRace"][borrowck.ErrGoroutineBorrowEscape] == 0 {
			t.Errorf("expected E009 in badLoopGoroutineRace, got:%s", formatDiags(res))
		}
		if byFn["badMutexGuardEscape$closure1"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 in badMutexGuardEscape$closure1, got:%s", formatDiags(res))
		}
		if byFn["badMutexReborrowEscape$closure1"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 in badMutexReborrowEscape$closure1, got:%s", formatDiags(res))
		}
		if byFn["badMutexReturnGuard$closure1"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 in badMutexReturnGuard$closure1, got:%s", formatDiags(res))
		}
		if byFn["badRWMutexWriteInRLock$closure1"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in badRWMutexWriteInRLock$closure1, got:%s", formatDiags(res))
		}
		if byFn["badMutexPreExistingAlias"][borrowck.ErrUseAfterMove] < 2 {
			t.Errorf("expected >=2 E001 in badMutexPreExistingAlias, got:%s", formatDiags(res))
		}
		if byFn["badMutexWrapBorrow"][borrowck.ErrGoroutineBorrowEscape] == 0 {
			t.Errorf("expected E009 in badMutexWrapBorrow, got:%s", formatDiags(res))
		}
		if byFn["badMutexReentrantDeadlock$closure1"][borrowck.ErrBorrowConflict] == 0 {
			t.Errorf("expected E003 in badMutexReentrantDeadlock$closure1, got:%s", formatDiags(res))
		}
	})
}

func TestRustParityCatalogue(t *testing.T) {
	t.Run("P01_NestedCallbackGuardEscape", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func NestedGuard(m own.Mutex[int]) {
	var escaped own.Mut[int]
	m.WithLock(func(g own.Mut[int]) {
		func() { escaped = g }()
	})
	escaped.Set(2)
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrRawPointerEscape)

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func NestedScalarRead(m own.Mutex[int]) int {
	var out int
	m.WithLock(func(g own.Mut[int]) {
		func() { out = g.Deref() }()
	})
	return out
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P02_DiscardedAppendGuardEscape", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func AppendGuard(m own.Mutex[int], dst []own.Mut[int]) {
	m.WithLock(func(g own.Mut[int]) { _ = append(dst[:0], g) })
	dst[0].Set(2)
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrRawPointerEscape)
	})

	t.Run("P03_PanicPayloadGuardEscape", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func PanicGuard(m own.Mutex[int]) {
	m.WithLock(func(g own.Mut[int]) { panic(g) })
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrRawPointerEscape)

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func PanicIndependent(m own.Mutex[int]) {
	m.WithLock(func(g own.Mut[int]) {
		if g.Deref() < 0 {
			panic("negative value")
		}
	})
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P04_ErrorResultConcealsScopedPointer", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

type taggedError struct{ p *int }

func (e taggedError) Error() string { return "guard" }

func ErrorGuard(m own.Mutex[int]) error {
	return own.WithLock(m, func(g own.Mut[int]) error {
		return own.WithMut(g, func(p *int) error {
			var e error = taggedError{p}
			return e
		})
	})
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrRawPointerEscape)

		good := `package probe

import (
	"errors"
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

func IndependentError(m own.Mutex[int]) error {
	return own.WithLock(m, func(g own.Mut[int]) error {
		return own.WithMut(g, func(p *int) error {
			if *p < 0 {
				return fmt.Errorf("negative: %d", *p)
			}
			return errors.New("independent")
		})
	})
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P05_SharedPreservesBorrowOrigin", func(t *testing.T) {
		badReturn := `package probe

import "github.com/uhvesta/go-borrow/own"

func SharedWrap() own.Shared[own.Mut[int]] {
	x := own.New(0)
	return own.NewShared(x.BorrowMut())
}
`
		assertHasCode(t, checkSource(t, badReturn, borrowck.Options{StrictDrops: true}), borrowck.ErrDanglingBorrow)

		badOverlap := `package probe

import "github.com/uhvesta/go-borrow/own"

func BoxedUse() {
	x := own.New(1)
	v := own.NewShared(x.BorrowMut())
	r := x.Borrow()
	v.Deref().Set(42)
	_ = r.Deref()
}
`
		assertHasCode(t, checkSource(t, badOverlap, borrowck.Options{StrictDrops: true}), borrowck.ErrBorrowConflict)
	})

	t.Run("P06_BoxedBorrowIntoMutex", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func LockBox() own.Mutex[any] {
	x := own.New(0)
	var v any = x.BorrowMut()
	return own.NewMutex(v)
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrGoroutineBorrowEscape)

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func LockOwnedAny() own.Mutex[any] {
	var v any = 42
	return own.NewMutex(v)
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P07_SetAndReplaceSliceAliases", func(t *testing.T) {
		badSet := `package probe

import "github.com/uhvesta/go-borrow/own"

func SetSource() int {
	x := own.New([]int{})
	s := []int{1}
	x.Set(s)
	s[0] = 2
	return x.Get()[0]
}
`
		assertHasCode(t, checkSource(t, badSet, borrowck.Options{StrictDrops: true}), borrowck.ErrUseAfterMove)

		badReplace := `package probe

import "github.com/uhvesta/go-borrow/own"

func ReplaceSource() int {
	x := own.New([]int{})
	s := []int{1}
	_ = x.Replace(s)
	s[0] = 2
	return x.Get()[0]
}
`
		assertHasCode(t, checkSource(t, badReplace, borrowck.Options{StrictDrops: true}), borrowck.ErrUseAfterMove)

		badGuardSet := `package probe

import "github.com/uhvesta/go-borrow/own"

func GuardSet(m own.Mutex[[]int]) {
	s := []int{1}
	m.WithLock(func(g own.Mut[[]int]) { g.Set(s) })
	s[0] = 2
}
`
		assertHasCode(t, checkSource(t, badGuardSet, borrowck.Options{StrictDrops: true}), borrowck.ErrUseAfterMove)

		badFromBorrow := `package probe

import "github.com/uhvesta/go-borrow/own"

func FromBorrow(m own.Mutex[[]int]) int {
	x := own.New([]int{1})
	m.WithLock(func(g own.Mut[[]int]) { g.Set(x.Borrow().Deref()) })
	own.WithMutDo(x.BorrowMut(), func(p *[]int) { (*p)[0] = 3 })
	return own.WithLock(m, func(g own.Mut[[]int]) int { return g.Deref()[0] })
}
`
		assertHasCode(t, checkSource(t, badFromBorrow, borrowck.Options{StrictDrops: true}), borrowck.ErrShallowCopyAlias)

		goodFresh := `package probe

import "github.com/uhvesta/go-borrow/own"

func SetFresh(m own.Mutex[[]int]) {
	x := own.New([]int{})
	x.Set([]int{1, 2})
	_ = x.Replace([]int{3})
	m.WithLock(func(g own.Mut[[]int]) { g.Set([]int{4}) })
}
`
		assertNoDiags(t, checkSource(t, goodFresh, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P08_ReadOnlyWithSliceAlias", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func ReadAlias(x own.Ref[[]int]) {
	own.With(x, func(p *[]int) int {
		a := *p
		a[0] = 2
		return a[0]
	})
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrMutateWhileBorrowed)

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func ReadAliasOK(x own.Ref[[]int]) int {
	return own.With(x, func(p *[]int) int {
		a := *p
		return a[0]
	})
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P09_GenericDerefRequiresValueCopy", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func Snapshot[T any](s own.Shared[T]) T { return s.Deref() }

func GenericShared() int {
	s := own.NewShared([]int{0})
	a := Snapshot(s)
	a[0] = 8
	return s.Deref()[0]
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrShallowCopyAlias)

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func Snapshot[T any](s own.Shared[T]) T { return s.Deref() }

func GenericSharedScalar() int {
	s := own.NewShared(42)
	return Snapshot(s)
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P10_MoveOnlyOwnerWithScalarPayloadCannotShallowCopy", func(t *testing.T) {
		badOwner := `package probe

import "github.com/uhvesta/go-borrow/own"

func OwnerCopy() {
	x := own.New(own.New(1))
	a := x.Get()
	b := x.Get()
	a.Drop()
	b.Drop()
}
`
		assertHasCode(t, checkSource(t, badOwner, borrowck.Options{StrictDrops: true}), borrowck.ErrShallowCopyAlias)

		badGuard := `package probe

import "github.com/uhvesta/go-borrow/own"

func GuardOwnerCopy(m own.Mutex[own.Own[int]]) {
	m.WithLock(func(g own.Mut[own.Own[int]]) {
		x := g.Deref()
		x.Drop()
	})
}
`
		assertHasCode(t, checkSource(t, badGuard, borrowck.Options{StrictDrops: true}), borrowck.ErrShallowCopyAlias)

		goodScalar := `package probe

import "github.com/uhvesta/go-borrow/own"

func ScalarGet() int {
	x := own.New(1)
	return x.Get()
}
`
		assertNoDiags(t, checkSource(t, goodScalar, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P11_RangeCannotConsumeOwnedSliceTwice", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func RangeOwners() {
	xs := []own.Own[int]{own.New(1)}
	for _, x := range xs {
		x.Drop()
	}
	for _, x := range xs {
		x.Drop()
	}
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		goodIndexBorrow := `package probe

import "github.com/uhvesta/go-borrow/own"

func RangeBorrowByIndex() int {
	xs := []own.Own[int]{own.New(1)}
	sum := 0
	for i := range xs {
		r := xs[i].Borrow()
		sum += r.Deref()
	}
	for i := range xs {
		sum += xs[i].Get()
	}
	return sum
}
`
		assertNoDiags(t, checkSource(t, goodIndexBorrow, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P12_CopyBuiltinRejectsMoveOnlyElements", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func BulkOwners() {
	src := []own.Own[int]{own.New(1)}
	dst := make([]own.Own[int], 1)
	copy(dst, src)
	src[0].Drop()
	dst[0].Drop()
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrShallowCopyAlias)

		goodBytes := `package probe

func CopyBytes(dst, src []byte) int {
	return copy(dst, src)
}
`
		assertNoDiags(t, checkSource(t, goodBytes, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P13_PointerValuedFieldsNotDisjoint", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func BorrowThroughPointerFields() int {
	type Pair struct{ A, B *int }
	n := new(int)
	p := Pair{A: n, B: n}
	x := own.New(p)
	a := own.BorrowFieldMut(x.BorrowMut(), func(p *Pair) *int { return p.A })
	b := own.BorrowFieldMut(x.BorrowMut(), func(p *Pair) *int { return p.B })
	a.Set(1)
	b.Set(2)
	return a.Deref()
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrBorrowConflict)

		goodValueFields := `package probe

import "github.com/uhvesta/go-borrow/own"

func BorrowValueFields() int {
	type Pair struct{ A, B int }
	x := own.New(Pair{A: 1, B: 2})
	a := own.BorrowFieldMut(x.BorrowMut(), func(p *Pair) *int { return &p.A })
	b := own.BorrowFieldMut(x.BorrowMut(), func(p *Pair) *int { return &p.B })
	a.Set(10)
	b.Set(20)
	return a.Deref() + b.Deref()
}
`
		assertNoDiags(t, checkSource(t, goodValueFields, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P14_ProjectionCannotBorrowExternalVar", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func ExternalProjection() int {
	x := own.New(0)
	y := 0
	g := own.BorrowFieldMut(x.BorrowMut(), func(_ *int) *int { return &y })
	y = 1
	g.Set(2)
	return y
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrRawPointerEscape)
	})

	t.Run("P15_FreshCallbackResultAllowed", func(t *testing.T) {
		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func FreshReturn(m own.Mutex[int]) []int {
	return own.WithLock(m, func(g own.Mut[int]) []int { return []int{42} })
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))

		badAliased := `package probe

import "github.com/uhvesta/go-borrow/own"

func AliasedReturn(m own.Mutex[[]int]) []int {
	return own.WithLock(m, func(g own.Mut[[]int]) []int { return g.Deref() })
}
`
		assertHasCode(t, checkSource(t, badAliased, borrowck.Options{StrictDrops: true}), borrowck.ErrShallowCopyAlias)
	})

	t.Run("P16_CloneHeldMutexHandleAllowed", func(t *testing.T) {
		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func CloneSharedRead(m own.Mutex[int]) int {
	return own.WithLock(m, func(g own.Mut[int]) int {
		h := m.Clone()
		_ = h
		return g.Deref()
	})
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P17_IndependentMutexFieldsAllowed", func(t *testing.T) {
		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func IndependentFields() {
	p := struct{ A, B own.Mutex[int] }{own.NewMutex(0), own.NewMutex(0)}
	p.A.WithLock(func(g own.Mut[int]) {
		p.B.WithLock(func(h own.Mut[int]) { h.Set(1) })
	})
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P18_ReentryThroughCloneRejected", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func CloneReentry(m own.Mutex[int]) {
	h := m.Clone()
	m.WithLock(func(g own.Mut[int]) {
		h.WithLock(func(hg own.Mut[int]) { hg.Set(0) })
	})
}
`
		assertHasCode(t, checkSource(t, bad, borrowck.Options{StrictDrops: true}), borrowck.ErrBorrowConflict)
	})

	t.Run("P19_DeferredClosureKeepsBorrowLive", func(t *testing.T) {
		badMove := `package probe

import "github.com/uhvesta/go-borrow/own"

func DeferWriteIntoMutex() own.Mutex[own.Own[[]int]] {
	s := own.New([]int{1})
	m := s.BorrowMut()
	defer func() { own.WithMutDo(m, func(p *[]int) { (*p)[0] = 9 }) }()
	return own.NewMutex(s)
}
`
		assertHasCode(t, checkSource(t, badMove, borrowck.Options{StrictDrops: true}), borrowck.ErrMoveWhileBorrowed)

		badRead := `package probe

import "github.com/uhvesta/go-borrow/own"

func DeferReadAfterSet() (seen int) {
	x := own.New(1)
	r := x.Borrow()
	defer func() { seen = r.Deref() }()
	x.Set(2)
	return 0
}
`
		assertHasCode(t, checkSource(t, badRead, borrowck.Options{StrictDrops: true}), borrowck.ErrMutateWhileBorrowed)

		badNamed := `package probe

import "github.com/uhvesta/go-borrow/own"

func DeferNamedClosure() (seen int) {
	x := own.New(1)
	r := x.Borrow()
	f := func() { seen = r.Deref() }
	defer f()
	x.Set(2)
	return 0
}
`
		assertHasCode(t, checkSource(t, badNamed, borrowck.Options{StrictDrops: true}), borrowck.ErrMutateWhileBorrowed)

		goodNoBorrow := `package probe

import (
	"os"

	"github.com/uhvesta/go-borrow/own"
)

func DeferNoBorrow() {
	x := own.New(1)
	defer func() { _ = 1 }()
	x.Set(2)
}

func DeferDropOnly() error {
	f, err := os.Open("x")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return nil
}
`
		assertNoDiags(t, checkSource(t, goodNoBorrow, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P20_DeferredCallArgBorrowsLiveUntilExit", func(t *testing.T) {
		badShared := `package probe

import "github.com/uhvesta/go-borrow/own"

var Seen int

func Read(r own.Ref[[]int]) { Seen = own.With(r, func(p *[]int) int { return (*p)[0] }) }

func Take(o own.Own[[]int]) own.Own[[]int] { return o }

func DeferArgThenMove() own.Own[[]int] {
	x := own.New([]int{1})
	defer Read(x.Borrow())
	y := Take(x)
	own.WithMutDo(y.BorrowMut(), func(p *[]int) { (*p)[0] = 2 })
	return y
}
`
		assertHasCode(t, checkSource(t, badShared, borrowck.Options{StrictDrops: true}), borrowck.ErrMoveWhileBorrowed)

		badMut := `package probe

import "github.com/uhvesta/go-borrow/own"

func DeferMutArgThenRead() int {
	x := own.New(1)
	defer own.WithMutDo(x.BorrowMut(), func(p *int) { *p = 9 })
	return x.Get()
}
`
		assertHasCode(t, checkSource(t, badMut, borrowck.Options{StrictDrops: true}), borrowck.ErrReadWhileMutBorrowed)

		goodPlain := `package probe

import "github.com/uhvesta/go-borrow/own"

func LogInt(v int) { _ = v }

func DeferPlainArg() int {
	x := own.New(1)
	defer LogInt(x.Get())
	x.Set(2)
	return x.Get()
}
`
		assertNoDiags(t, checkSource(t, goodPlain, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P21_BoxedOwnInAnyCannotConsumeTwice", func(t *testing.T) {
		badTwice := `package probe

import "github.com/uhvesta/go-borrow/own"

func Take(o own.Own[[]int]) own.Own[[]int] { return o }

func AnyTwice() (own.Own[[]int], own.Own[[]int]) {
	var i any = own.New([]int{1})
	a := Take(i.(own.Own[[]int]))
	b := Take(i.(own.Own[[]int]))
	return a, b
}
`
		assertHasCode(t, checkSource(t, badTwice, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		badCopy := `package probe

import "github.com/uhvesta/go-borrow/own"

func Consume(o own.Own[int]) { o.Drop() }

func IfaceCopyOnly() {
	x := own.New(1)
	var i any = x
	j := i
	_ = j
	Consume(i.(own.Own[int]))
}
`
		assertHasCode(t, checkSource(t, badCopy, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		badPassTwice := `package probe

import "github.com/uhvesta/go-borrow/own"

func ConsumeAny(o any) { _ = o }

func IfacePassTwice() {
	var i any = own.New(1)
	ConsumeAny(i)
	ConsumeAny(i)
}
`
		assertHasCode(t, checkSource(t, badPassTwice, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		badStructAny := `package probe

import "github.com/uhvesta/go-borrow/own"

type Box struct{ V any }

func Consume(o own.Own[int]) { o.Drop() }

func StructAnyDup() {
	b := Box{V: own.New(1)}
	c := b
	Consume(b.V.(own.Own[int]))
	Consume(c.V.(own.Own[int]))
}
`
		resStruct := checkSource(t, badStructAny, borrowck.Options{StrictDrops: true})
		if len(resStruct.diags) == 0 {
			t.Fatalf("expected move error for StructAnyDup, got 0 diagnostics")
		}

		badFromFunc := `package probe

import "github.com/uhvesta/go-borrow/own"

func Consume(o own.Own[int]) { o.Drop() }
func mk() any                { return own.New(1) }

func IfaceFromFuncDup() {
	i := mk()
	Consume(i.(own.Own[int]))
	Consume(i.(own.Own[int]))
}
`
		assertHasCode(t, checkSource(t, badFromFunc, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		badTypeSwitch := `package probe

import "github.com/uhvesta/go-borrow/own"

func Consume(o own.Own[int]) { o.Drop() }

func IfaceSwitchDup() {
	var i any = own.New(1)
	switch v := i.(type) {
	case own.Own[int]:
		Consume(v)
	}
	Consume(i.(own.Own[int]))
}
`
		assertHasCode(t, checkSource(t, badTypeSwitch, borrowck.Options{StrictDrops: true}), borrowck.ErrDoubleMove)

		goodOnceAndScalars := `package probe

import "github.com/uhvesta/go-borrow/own"

func Take(o own.Own[[]int]) own.Own[[]int] { return o }

func AnyOnce() own.Own[[]int] {
	var i any = own.New([]int{1})
	return Take(i.(own.Own[[]int]))
}

func AnyScalarTwice() int {
	var i any = 42
	j := i
	return i.(int) + j.(int)
}
`
		assertNoDiags(t, checkSource(t, goodOnceAndScalars, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P22_ClosureCapturingMutCalledTwice", func(t *testing.T) {
		goodTwice := `package probe

import "github.com/uhvesta/go-borrow/own"

func Twice(m own.Mutex[int]) {
	m.WithLock(func(g own.Mut[int]) {
		inc := func() { g.Set(g.Deref() + 1) }
		inc()
		inc()
	})
}

func TwoCallsReadOnly(m own.Mutex[int]) int {
	return own.WithLock(m, func(g own.Mut[int]) int {
		rd := func() int { return g.Deref() }
		return rd() + rd()
	})
}
`
		assertNoDiags(t, checkSource(t, goodTwice, borrowck.Options{StrictDrops: true}))

		badConflict := `package probe

import "github.com/uhvesta/go-borrow/own"

func Conflict(m own.Mutex[int]) int {
	return own.WithLock(m, func(g own.Mut[int]) int {
		inc := func() { g.Set(g.Deref() + 1) }
		inc()
		v := g.Deref()
		inc()
		return v
	})
}
`
		resConflict := checkSource(t, badConflict, borrowck.Options{StrictDrops: true})
		assertHasCode(t, resConflict, borrowck.ErrReadWhileMutBorrowed)
		if len(resConflict.diags) != 1 {
			t.Errorf("expected exactly 1 diagnostic (genuine E005 on g.Deref(), no spurious E004/E005 on inc()), got %d:%s", len(resConflict.diags), formatDiags(resConflict))
		}
	})

	t.Run("P23_DisjointFieldProjectionsThroughMut", func(t *testing.T) {
		goodSplit := `package probe

import "github.com/uhvesta/go-borrow/own"

type Pt struct{ X, Y int }

func SplitThroughMut(m own.Mut[Pt]) {
	a := own.BorrowFieldMut(m.ReborrowMut(), func(p *Pt) *int { return &p.X })
	b := own.BorrowFieldMut(m.ReborrowMut(), func(p *Pt) *int { return &p.Y })
	a.Set(b.Deref())
	b.Set(1)
}

func GuardSplitFields(mu own.Mutex[Pt]) {
	mu.WithLock(func(g own.Mut[Pt]) {
		a := own.BorrowFieldMut(g.ReborrowMut(), func(p *Pt) *int { return &p.X })
		b := own.BorrowFieldMut(g.ReborrowMut(), func(p *Pt) *int { return &p.Y })
		a.Set(b.Deref())
		b.Set(1)
	})
}
`
		assertNoDiags(t, checkSource(t, goodSplit, borrowck.Options{StrictDrops: true}))

		badSameField := `package probe

import "github.com/uhvesta/go-borrow/own"

type Pt struct{ X, Y int }

func SameFieldThroughMut(m own.Mut[Pt]) {
	a := own.BorrowFieldMut(m.ReborrowMut(), func(p *Pt) *int { return &p.X })
	b := own.BorrowFieldMut(m.ReborrowMut(), func(p *Pt) *int { return &p.X })
	a.Set(b.Deref())
	b.Set(1)
}
`
		assertHasCode(t, checkSource(t, badSameField, borrowck.Options{StrictDrops: true}), borrowck.ErrBorrowConflict)
	})

	t.Run("P24_P25_ScopedGuardHelperAndCopyEscape", func(t *testing.T) {
		badHelper := `package probe

import "github.com/uhvesta/go-borrow/own"

func saveGuard(dst []own.Mut[int], g own.Mut[int]) { dst[0] = g }

func HelperEscapesGuard(m own.Mutex[int]) own.Mut[int] {
	dst := make([]own.Mut[int], 1)
	m.WithLock(func(g own.Mut[int]) {
		saveGuard(dst, g)
	})
	return dst[0]
}
`
		assertHasCode(t, checkSource(t, badHelper, borrowck.Options{StrictDrops: true}), borrowck.ErrRawPointerEscape)

		badCopy := `package probe

import "github.com/uhvesta/go-borrow/own"

func CopyScopedPtr(m own.Mutex[int]) *int {
	dst := make([]*int, 1)
	m.WithLock(func(g own.Mut[int]) {
		own.WithMutDo(g, func(p *int) {
			copy(dst, []*int{p})
		})
	})
	return dst[0]
}

func CopyBoxedGuard(m own.Mutex[int]) any {
	dst := make([]any, 1)
	m.WithLock(func(g own.Mut[int]) {
		copy(dst, []any{g})
	})
	return dst[0]
}
`
		resCopy := checkSource(t, badCopy, borrowck.Options{StrictDrops: true})
		assertHasCode(t, resCopy, borrowck.ErrRawPointerEscape)
		if len(resCopy.diags) < 2 {
			t.Errorf("expected E011 for both CopyScopedPtr and CopyBoxedGuard, got:%s", formatDiags(resCopy))
		}

		goodCopyAndHelper := `package probe

import "github.com/uhvesta/go-borrow/own"

func inc(g own.Mut[int], delta int) { g.Set(g.Deref() + delta) }

func SafeHelperAndScalarCopy(m own.Mutex[int], r own.Ref[[]int]) []int {
	m.WithLock(func(g own.Mut[int]) {
		inc(g, 1)
	})
	out := make([]int, 2)
	_ = own.With(r, func(p *[]int) int {
		copy(out, *p)
		return len(out)
	})
	return out
}
`
		assertNoDiags(t, checkSource(t, goodCopyAndHelper, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P26_ClosureAndMethodValueArgsAndFields", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func run(f func())        { f() }
func runInt(f func(int))  { f(9) }

type Holder struct{ fn func() }

func ArgWriteWhileBorrowed() int {
	x := own.New(1)
	r := x.Borrow()
	run(func() { x.Set(2) })
	return r.Deref()
}

func ArgDropThenDrop() {
	x := own.New(1)
	run(func() { x.Drop() })
	x.Drop()
}

func StoredMethodValArg() int {
	x := own.New(1)
	r := x.Borrow()
	set := x.Set
	runInt(set)
	return r.Deref()
}

func StructFieldClosureMutates() int {
	x := own.New(1)
	r := x.Borrow()
	h := Holder{fn: func() { x.Set(2) }}
	h.fn()
	return r.Deref()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["ArgWriteWhileBorrowed"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in ArgWriteWhileBorrowed, got:%s", formatDiags(res))
		}
		if byFn["ArgDropThenDrop"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in ArgDropThenDrop, got:%s", formatDiags(res))
		}
		if byFn["StoredMethodValArg"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in StoredMethodValArg, got:%s", formatDiags(res))
		}
		if byFn["StructFieldClosureMutates"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in StructFieldClosureMutates, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func run(f func()) { f() }

func ArgWriteAfterLastUse() int {
	x := own.New(1)
	r := x.Borrow()
	v := r.Deref()
	run(func() { x.Set(2) })
	return v + x.Get()
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P27_DuplicateMutInCompositeLiteral", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

type Pair struct {
	A own.Mut[int]
	B own.Mut[int]
}

func LiteralDupMut() {
	x := own.New(1)
	m := x.BorrowMut()
	p := Pair{A: m, B: m}
	p.A.Set(2)
	p.B.Set(3)
}

func SliceLiteralDupMut() {
	x := own.New(1)
	m := x.BorrowMut()
	ms := []own.Mut[int]{m, m}
	ms[0].Set(2)
	ms[1].Set(3)
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["LiteralDupMut"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in LiteralDupMut, got:%s", formatDiags(res))
		}
		if byFn["SliceLiteralDupMut"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in SliceLiteralDupMut, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

type Pair struct {
	A own.Mut[int]
	B own.Mut[int]
}

func TwoDistinctMutsInStruct() int {
	x := own.New(1)
	y := own.New(2)
	m1 := x.BorrowMut()
	m2 := y.BorrowMut()
	p := Pair{A: m1, B: m2}
	p.A.Set(10)
	p.B.Set(20)
	return x.Get() + y.Get()
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P28_P29_OwnWrapAndSharedClonePreserveBorrowOrigins", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func OwnWrapEscape() own.Mut[int] {
	x := own.New(1)
	w := own.New(x.BorrowMut())
	return w.IntoInner()
}

func OwnWrapAlias() {
	x := own.New(1)
	w := own.New(x.BorrowMut())
	m2 := x.BorrowMut()
	m1 := w.IntoInner()
	m1.Set(2)
	m2.Set(3)
}

func SharedCloneEscape() own.Shared[own.Ref[int]] {
	x := own.New(1)
	s := own.NewShared(x.Borrow())
	return s.Clone()
}

func SharedCloneAlias() int {
	x := own.New(1)
	s := own.NewShared(x.Borrow())
	c := s.Clone()
	x.Set(2)
	return c.Deref().Deref()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["OwnWrapEscape"][borrowck.ErrDanglingBorrow] == 0 {
			t.Errorf("expected E007 in OwnWrapEscape, got:%s", formatDiags(res))
		}
		if byFn["OwnWrapAlias"][borrowck.ErrBorrowConflict] == 0 && byFn["OwnWrapAlias"][borrowck.ErrMoveWhileBorrowed] == 0 {
			t.Errorf("expected E003/E006 in OwnWrapAlias, got:%s", formatDiags(res))
		}
		if byFn["SharedCloneEscape"][borrowck.ErrDanglingBorrow] == 0 {
			t.Errorf("expected E007 in SharedCloneEscape, got:%s", formatDiags(res))
		}
		if byFn["SharedCloneAlias"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in SharedCloneAlias, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func SharedCloneOwnedData() own.Shared[int] {
	s := own.NewShared(42)
	return s.Clone()
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P30_P31_P43_MixedOwnRefStructsAndSliceOfOwners", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

type Mixed struct {
	Owned    own.Own[int]
	Borrowed own.Ref[int]
}

func CopyMixedStruct() {
	y := own.New(1)
	m := Mixed{Owned: own.New(2), Borrowed: y.Borrow()}
	n := m
	m.Owned.Drop()
	n.Owned.Drop()
}

func AliasSliceOfOwners() {
	s := []own.Own[int]{own.New(1)}
	a := s
	s[0].Drop()
	a[0].Drop()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["CopyMixedStruct"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in CopyMixedStruct, got:%s", formatDiags(res))
		}
		if byFn["AliasSliceOfOwners"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in AliasSliceOfOwners, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

type Mixed struct {
	Owned    own.Own[int]
	Borrowed own.Ref[int]
}

func MutBorrowOwnedFieldInMixed() int {
	y := own.New(1)
	m := Mixed{Owned: own.New(2), Borrowed: y.Borrow()}
	bm := m.Owned.BorrowMut()
	bm.Set(3)
	return m.Borrowed.Deref() + m.Owned.Get()
}

func AppendSliceOfOwners() int {
	var xs []own.Own[int]
	xs = append(xs, own.New(1))
	xs = append(xs, own.New(2))
	sum := 0
	for i := range xs {
		sum += xs[i].Get()
	}
	return sum
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P32_P33_P34_P40_GenericsMethodsClosuresFieldsAndSwap", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

type Box[T any] struct{}

func (Box[T]) Dup(x T) (T, T)                { return x, x }
func (Box[T]) Snapshot(s own.Shared[T]) T    { return s.Deref() }

func LockedSnapshot[T any](m own.Mutex[T]) T {
	return own.WithLock(m, func(g own.Mut[T]) T { return g.Deref() })
}

type Wrap[T any] struct{ V T }

func DupField[T any](w Wrap[T]) (T, T) { return w.V, w.V }

func GenericMethodDup() {
	var b Box[own.Own[int]]
	x := own.New(1)
	p, q := b.Dup(x)
	p.Drop()
	q.Drop()
}

func GenericMethodShared() []int {
	var b Box[[]int]
	s := own.NewShared([]int{1, 2})
	return b.Snapshot(s)
}

func GenericClosureDeref() []int {
	m := own.NewMutex([]int{1, 2})
	return LockedSnapshot(m)
}

func GenericFieldDup() {
	w := Wrap[own.Own[int]]{V: own.New(1)}
	a, b := DupField(w)
	a.Drop()
	b.Drop()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["GenericMethodDup"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in GenericMethodDup, got:%s", formatDiags(res))
		}
		if byFn["GenericMethodShared"][borrowck.ErrShallowCopyAlias] == 0 {
			t.Errorf("expected E010 in GenericMethodShared, got:%s", formatDiags(res))
		}
		if byFn["GenericClosureDeref"][borrowck.ErrShallowCopyAlias] == 0 {
			t.Errorf("expected E010 in GenericClosureDeref, got:%s", formatDiags(res))
		}
		if byFn["GenericFieldDup"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in GenericFieldDup, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

type Pair[T any] struct{ A, B T }

func Swap[T any](p Pair[T]) Pair[T] {
	return Pair[T]{A: p.B, B: p.A}
}

func SwapOwnedPair() Pair[own.Own[int]] {
	p := Pair[own.Own[int]]{A: own.New(1), B: own.New(2)}
	return Swap(p)
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P35_P36_P37_ChannelBoxedBorrowAndGoroutineMovesAndCaptures", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func consumeBoth(a, b own.Own[int]) {
	a.Drop()
	b.Drop()
}

func SendBoxedBorrow(ch chan any) {
	x := own.New(1)
	ch <- any(x.BorrowMut())
}

func GoDoubleMove() {
	x := own.New(1)
	go consumeBoth(x, x)
}

func GoReassignCapture() int {
	x := own.New(1)
	go func() { x.Drop() }()
	x = own.New(42)
	return x.Get()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["SendBoxedBorrow"][borrowck.ErrGoroutineBorrowEscape] == 0 {
			t.Errorf("expected E009 in SendBoxedBorrow, got:%s", formatDiags(res))
		}
		if byFn["GoDoubleMove"][borrowck.ErrDoubleMove] == 0 {
			t.Errorf("expected E002 in GoDoubleMove, got:%s", formatDiags(res))
		}
		if byFn["GoReassignCapture"][borrowck.ErrGoroutineBorrowEscape] == 0 {
			t.Errorf("expected E009 in GoReassignCapture, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func consume(o own.Own[int]) { o.Drop() }

func ValidGoTransfers() int {
	x := own.New(1)
	go consume(x)

	y := own.New(2)
	go func() { y.Drop() }()

	z := own.New(3)
	go func(o own.Own[int]) { o.Drop() }(z)
	z = own.New(42)
	return z.Get()
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("P38_P39_P41_P42_NestedFieldsRangeScalarsFreshSliceAndRefOfRef", func(t *testing.T) {
		good := `package probe

import "github.com/uhvesta/go-borrow/own"

type Inner struct{ A, B int }
type Outer struct{ In Inner }

func NestedFieldSplit() int {
	x := own.New(Outer{})
	a := own.BorrowFieldMut(x.BorrowMut(), func(p *Outer) *int { return &p.In.A })
	b := own.BorrowFieldMut(x.BorrowMut(), func(p *Outer) *int { return &p.In.B })
	a.Set(1)
	b.Set(2)
	return a.Deref()
}

func DirectSplitMutParam(m own.Mut[Inner]) {
	a := own.BorrowFieldMut(m, func(p *Inner) *int { return &p.A })
	b := own.BorrowFieldMut(m, func(p *Inner) *int { return &p.B })
	a.Set(1)
	b.Set(2)
}

func RangeMutWithIndex(ms []own.Mut[int]) {
	for i, m := range ms {
		m.Set(i)
	}
}

func ReturnRefRangeIndex() int {
	x := own.New(1)
	rs := []own.Ref[int]{x.Borrow()}
	k := 0
	for i := range rs {
		k = i
	}
	x.Set(2)
	return k
}

func SliceFreshByGuard(m own.Mutex[int]) []int {
	return own.WithLock(m, func(g own.Mut[int]) []int {
		fresh := []int{1, 2, 3}
		return fresh[:g.Deref()]
	})
}

func MakeLenCopyInWith(r own.Ref[[]int]) []int {
	return own.With(r, func(p *[]int) []int {
		out := make([]int, len(*p))
		copy(out, *p)
		out[0]++
		return out
	})
}

func AppendCloneInWith(r own.Ref[[]int]) []int {
	return own.With(r, func(p *[]int) []int {
		return append([]int(nil), (*p)...)
	})
}

func DerefNestedRef(r own.Ref[own.Ref[int]]) own.Ref[int] {
	return r.Deref()
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))

		badControls := `package probe

import "github.com/uhvesta/go-borrow/own"

type Inner struct{ A, B int }
type PtrOuter struct{ In *Inner }

func NestedPtrFieldConflict() {
	x := own.New(PtrOuter{In: &Inner{}})
	a := own.BorrowFieldMut(x.BorrowMut(), func(p *PtrOuter) *int { return &p.In.A })
	b := own.BorrowFieldMut(x.BorrowMut(), func(p *PtrOuter) *int { return &p.In.B })
	a.Set(1)
	b.Set(2)
}

func SubsliceBorrowedStillRejected(r own.Ref[[]int]) []int {
	return own.With(r, func(p *[]int) []int {
		return (*p)[:1]
	})
}
`
		resCtrl := checkSource(t, badControls, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range resCtrl.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["NestedPtrFieldConflict"][borrowck.ErrBorrowConflict] == 0 {
			t.Errorf("expected E003 in NestedPtrFieldConflict, got:%s", formatDiags(resCtrl))
		}
		if byFn["SubsliceBorrowedStillRejected$closure1"][borrowck.ErrRawPointerEscape] == 0 {
			t.Errorf("expected E011 in SubsliceBorrowedStillRejected, got:%s", formatDiags(resCtrl))
		}
	})

	t.Run("Run3_AdditionalEvidence_AliasSet_FieldAlias_CloneNil_DeferDrop", func(t *testing.T) {
		bad := `package probe

import "github.com/uhvesta/go-borrow/own"

func AliasGuardSet(m own.Mutex[[]int]) {
	s := []int{1}
	alias := s
	m.WithLock(func(g own.Mut[[]int]) { g.Set(s) })
	alias[0] = 9
}

func ReadFieldAlias(r own.Ref[[]int]) int {
	return own.With(r, func(p *[]int) int {
		var box struct{ s []int }
		box.s = *p
		box.s[0] = 9
		return box.s[0]
	})
}

func CloneNilOwned() {
	x := own.New(own.New(1))
	y := own.Clone(x.Borrow(), nil)
	x.Drop()
	y.Drop()
}

func DeferReadsDropped() int {
	x := own.New(1)
	out := 0
	defer func() { out = x.Get() }()
	x.Drop()
	return out
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			if byFn[d.FuncName] == nil {
				byFn[d.FuncName] = make(map[string]int)
			}
			byFn[d.FuncName][d.Code]++
		}
		if byFn["AliasGuardSet"][borrowck.ErrUseAfterMove] == 0 || byFn["AliasGuardSet"][borrowck.ErrDoubleMove] != 0 {
			t.Errorf("expected only E001 (no spurious E002) in AliasGuardSet, got:%s", formatDiags(res))
		}
		if byFn["ReadFieldAlias$closure1"][borrowck.ErrMutateWhileBorrowed] == 0 {
			t.Errorf("expected E004 in ReadFieldAlias, got:%s", formatDiags(res))
		}
		if byFn["CloneNilOwned"][borrowck.ErrShallowCopyAlias] == 0 {
			t.Errorf("expected E010 in CloneNilOwned, got:%s", formatDiags(res))
		}
		if byFn["DeferReadsDropped"][borrowck.ErrUseAfterMove] == 0 {
			t.Errorf("expected E001 in DeferReadsDropped, got:%s", formatDiags(res))
		}

		good := `package probe

import "github.com/uhvesta/go-borrow/own"

func CleanGuardSetNoAlias(m own.Mutex[[]int]) {
	s := []int{1}
	m.WithLock(func(g own.Mut[[]int]) { g.Set(s) })
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("Run4_P44_to_P53_MethodExprs_Wrappers_Slices_EmbeddedFields", func(t *testing.T) {
		bad := `package probe

import (
	"bytes"

	"github.com/uhvesta/go-borrow/own"
)

type EmbeddedBase struct{ A own.Own[int] }
type EmbeddedOuter struct{ EmbeddedBase }

func P44_StoredOwnMethodExprDrop() int {
	x := own.New(42)
	dropFn := (*own.Own[int]).Drop
	dropFn(&x)
	return x.Get()
}

func P45_CloneCallbackMutates() int {
	x := own.New([]int{1})
	y := own.Clone(x.Borrow(), func(s []int) []int {
		s[0] = 99
		return append([]int(nil), s...)
	})
	_ = y
	return own.With(x.Borrow(), func(p *[]int) int { return (*p)[0] })
}

func P46_OwnGetUnwrapsBorrow() own.Ref[int] {
	x := own.New(7)
	box := own.New(x.Borrow())
	return box.Get()
}

func P47_SharedBorrowIntoGoroutine() {
	x := own.New(7)
	sh := own.NewShared(x.Borrow())
	go func(s own.Shared[own.Ref[int]]) { _ = s.Deref().Deref() }(sh)
	x.Drop()
}

func P48_MutexSetStoresLocalBorrow(m own.Mutex[any]) {
	x := own.New(7)
	m.WithLock(func(g own.Mut[any]) {
		g.Set(x.Borrow())
	})
	x.Drop()
}

func P49_SliceExprOnOwnedSlice() int {
	xs := []own.Own[int]{own.New(1)}
	sub := xs[:]
	xs[0].Set(9)
	return sub[0].Get()
}

func P49_SubsliceOfBufferBytes() byte {
	var buf bytes.Buffer
	buf.WriteString("hello")
	sub := buf.Bytes()[:2]
	buf.WriteString("world")
	return sub[0]
}

func P50_AppendCopiesOwnedSlice() int {
	xs := []own.Own[int]{own.New(1)}
	ys := append(xs, own.New(2))
	xs[0].Set(9)
	return ys[0].Get()
}

func P51_CommaOkMapLookupMovesOwned() int {
	m := map[int]own.Own[int]{1: own.New(1)}
	v1, ok := m[1]
	v2, _ := m[1]
	_ = ok
	v1.Set(9)
	return v2.Get()
}

func P52_CopyPropagatesRefOrigins() own.Ref[int] {
	x := own.New(1)
	src := []own.Ref[int]{x.Borrow()}
	dst := make([]own.Ref[int], 1)
	copy(dst, src)
	return dst[0]
}

func P53_EmbeddedPromotedFieldAlias() int {
	o := EmbeddedOuter{EmbeddedBase: EmbeddedBase{A: own.New(1)}}
	m1 := o.A.BorrowMut()
	m2 := o.EmbeddedBase.A.BorrowMut()
	m1.Set(10)
	m2.Set(20)
	return m1.Deref()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			base := d.FuncName
			if idx := strings.IndexByte(base, '$'); idx >= 0 {
				base = base[:idx]
			}
			if byFn[base] == nil {
				byFn[base] = make(map[string]int)
			}
			byFn[base][d.Code]++
		}
		for _, fnName := range []string{
			"P44_StoredOwnMethodExprDrop",
			"P45_CloneCallbackMutates",
			"P46_OwnGetUnwrapsBorrow",
			"P47_SharedBorrowIntoGoroutine",
			"P48_MutexSetStoresLocalBorrow",
			"P49_SliceExprOnOwnedSlice",
			"P49_SubsliceOfBufferBytes",
			"P50_AppendCopiesOwnedSlice",
			"P51_CommaOkMapLookupMovesOwned",
			"P52_CopyPropagatesRefOrigins",
			"P53_EmbeddedPromotedFieldAlias",
		} {
			if len(byFn[fnName]) == 0 {
				t.Errorf("expected diagnostic in %s, got:%s", fnName, formatDiags(res))
			}
		}
	})

	t.Run("Run4_P54_to_P62_ControlFlow_Closures_ScopedEscapes", func(t *testing.T) {
		bad := `package probe

import (
	"os"

	"github.com/uhvesta/go-borrow/own"
)

type BoxSlice struct{ S []int }
func (b BoxSlice) Mutate() { b.S[0] = 99 }

type BoxWithOwn struct{ X own.Own[int] }

func passthroughGuard(g own.Mut[int]) (own.Mut[int], int) { return g, 1 }

func P54_DoubleDeferDrop() {
	x := own.New(1)
	defer x.Drop()
	defer x.Drop()
}

func P55_ReturnOwnWhileDeferBorrows() own.Own[int] {
	x := own.New(1)
	r := x.Borrow()
	defer func() { _ = r.Deref() }()
	return x
}

func P55_PanicEscapesLocalBorrow() {
	x := own.New(1)
	panic(x.Borrow())
}

func P56_SwitchCaseConditionMoves() int {
	x := own.New(1)
	switch {
	case x.IntoInner() == 2:
		return 0
	case x.Get() == 1:
		return 1
	}
	return 2
}

func P57_RangeOverFuncYieldsMoved() int {
	x := own.New(1)
	seq := func(yield func(int) bool) {
		x.Drop()
		yield(1)
	}
	for range seq {
		return x.Get()
	}
	return 0
}

func P58_SliceOfClosuresMutates() int {
	x := own.New(1)
	r := x.Borrow()
	fs := []func(){func() { x.Set(88) }}
	fs[0]()
	return r.Deref()
}

func P59_ReturnClosureOverDroppedOwn() func() int {
	x := own.New(42)
	f := func() int { return x.Get() }
	x.Drop()
	return f
}

func P60_RefDerefValueMethodMutate() int {
	x := own.New(BoxSlice{S: []int{1}})
	x.Borrow().Deref().Mutate()
	return own.With(x.Borrow(), func(p *BoxSlice) int { return p.S[0] })
}

func P60_SharedCloneDerefWrite() int {
	s := own.NewShared([]int{1})
	s.Clone().Deref()[0] = 77
	return s.Deref()[0]
}

func P61_WithReadOnlyDropsOwnField() int {
	b := own.New(BoxWithOwn{X: own.New(42)})
	own.With(b.Borrow(), func(p *BoxWithOwn) int {
		p.X.Drop()
		return 0
	})
	return own.With(b.Borrow(), func(p *BoxWithOwn) int { return p.X.Get() })
}

func P62_MultiAssignEscapesGuard(m own.Mutex[int]) int {
	var escaped own.Mut[int]
	m.WithLock(func(g own.Mut[int]) {
		escaped, _ = passthroughGuard(g)
	})
	escaped.Set(99)
	return own.WithLock(m, func(g own.Mut[int]) int { return g.Deref() })
}

func P62_LocalClosureCapturesGuard(m own.Mutex[int]) int {
	var escaped own.Mut[int]
	save := func(g own.Mut[int]) { escaped = g }
	m.WithLock(func(g own.Mut[int]) {
		save(g)
	})
	escaped.Set(77)
	return own.WithLock(m, func(g own.Mut[int]) int { return g.Deref() })
}

func P62_RangeEscapesWithMutSlice(o own.Own[[][]int]) []int {
	return own.WithMut(o.BorrowMut(), func(p *[][]int) []int {
		for _, row := range *p {
			return row
		}
		return nil
	})
}

var _ *os.File
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			base := d.FuncName
			if idx := strings.IndexByte(base, '$'); idx >= 0 {
				base = base[:idx]
			}
			if byFn[base] == nil {
				byFn[base] = make(map[string]int)
			}
			byFn[base][d.Code]++
		}
		for _, fnName := range []string{
			"P54_DoubleDeferDrop",
			"P55_ReturnOwnWhileDeferBorrows",
			"P55_PanicEscapesLocalBorrow",
			"P56_SwitchCaseConditionMoves",
			"P57_RangeOverFuncYieldsMoved",
			"P58_SliceOfClosuresMutates",
			"P59_ReturnClosureOverDroppedOwn",
			"P60_RefDerefValueMethodMutate",
			"P60_SharedCloneDerefWrite",
			"P61_WithReadOnlyDropsOwnField",
			"P62_MultiAssignEscapesGuard",
			"P62_LocalClosureCapturesGuard",
			"P62_RangeEscapesWithMutSlice",
		} {
			if len(byFn[fnName]) == 0 {
				t.Errorf("expected diagnostic in %s, got:%s", fnName, formatDiags(res))
			}
		}
	})

	t.Run("Run4_P63_to_P72_Generics_Interfaces_Origins_Directives_Pointers_LimitReader", func(t *testing.T) {
		bad := `package probe

import (
	"io"
	"os"

	"github.com/uhvesta/go-borrow/own"
)

func dupGen[T any](x T) (T, T) { return x, x }
func cloneNilGen[T any](r own.Ref[T]) own.Own[T] { return own.Clone(r, nil) }

type GenBox[T any] struct{ S own.Shared[T] }
func (b GenBox[T]) Snapshot() T { return b.S.Deref() }
type GenWrapper struct{ GenBox[[]int] }

type GenPair[T, U any] struct {
	A T
	B U
}
func dupPairGen[T, U any](p GenPair[T, U]) (GenPair[T, U], GenPair[T, U]) { return p, p }
func dupSliceGen[T any](xs []T) ([]T, []T) { return xs, xs }

var globalAnySlot any
func storeGlobalGen[T any](v T) { globalAnySlot = v }
func consumeGen[T any](v T) { _ = v }

type Getter interface{ Get() int }
type OwnedBox struct{ V own.Own[[]int] }
func (b OwnedBox) Get() int { return own.With(b.V.Borrow(), func(p *[]int) int { return (*p)[0] }) }
func sinkGetter(g Getter) { _ = g.Get() }
func hideInAny(r own.Ref[int]) any { return r }

type Mixed struct {
	X own.Own[int]
	R own.Ref[int]
}
func makeMixed(r own.Ref[int]) Mixed { return Mixed{X: own.New(1), R: r} }

func firstAny(xs ...any) any { return xs[0] }

type MyOwn own.Own[[]int]
type OwnedWithMut struct {
	X own.Own[int]
	M own.Mut[int]
}
func consumeOwnedWithMut(s OwnedWithMut) { s.X.Drop() }

type Holder struct {
	X   own.Own[int]
	Buf []byte
}
func (h *Holder) Borrow() own.Ref[int] { return h.X.Borrow() }
func borrowPtrMut(p *own.Own[int]) own.Mut[int] { return p.BorrowMut() }
func aliasTwoPtrs(a, b *own.Own[int]) int { a.Set(10); b.Set(20); return a.Get() }

func P63_GenericFuncValDup() {
	fn := dupGen[own.Own[[]int]]
	a, b := fn(own.New([]int{1}))
	a.Drop()
	b.Drop()
}

func P63_EmbeddedGenericMethodSnapshot() []int {
	w := GenWrapper{GenBox: GenBox[[]int]{S: own.NewShared([]int{1})}}
	return w.Snapshot()
}

func P64_GenericCloneNilSlice() own.Own[[]int] {
	x := own.New([]int{1})
	return cloneNilGen(x.Borrow())
}

func P64_GenericSecondTypeParamDup() {
	p := GenPair[int, own.Own[[]int]]{A: 1, B: own.New([]int{1})}
	p1, p2 := dupPairGen(p)
	p1.B.Drop()
	p2.B.Drop()
}

func P64_GenericSliceDup() {
	a, b := dupSliceGen([]own.Own[[]int]{own.New([]int{1})})
	a[0].Drop()
	b[0].Drop()
}

func P65_GenericEscapesLockGuard(m own.Mutex[int]) {
	m.WithLock(func(g own.Mut[int]) {
		storeGlobalGen(g)
	})
}

func P65_GenericConsumeMutAllowsReuse() int {
	x := own.New(1)
	m := x.BorrowMut()
	consumeGen(m)
	m.Set(2)
	return x.Get()
}

func P66_NonEmptyInterfaceNoMove() int {
	b := OwnedBox{V: own.New([]int{1})}
	sinkGetter(b)
	sinkGetter(b)
	return b.Get()
}

func P66_DowncastMutTwice(a any) int {
	m1 := a.(own.Mut[int])
	m2 := a.(own.Mut[int])
	m1.Set(1)
	m2.Set(2)
	return m1.Deref()
}

func P66_InterfaceReturnDropsOrigin() int {
	x := own.New(1)
	a := hideInAny(x.Borrow())
	x.Set(42)
	return a.(own.Ref[int]).Deref()
}

func P66_WrapperReturnDropsOrigin() int {
	x := own.New(1)
	m := makeMixed(x.Borrow())
	x.Set(55)
	return m.R.Deref()
}

func P67_VariadicFirstAnyDangling() any {
	x := own.New(42)
	return firstAny(x.BorrowMut())
}

func P68_DefinedOwnCopiedTwice() {
	x := MyOwn(own.New([]int{1}))
	a := x
	b := x
	_, _ = a, b
}

func P68_StructWithMutNotMoved() int {
	y := own.New(1)
	s := OwnedWithMut{X: own.New(42), M: y.BorrowMut()}
	consumeOwnedWithMut(s)
	return s.X.Get()
}

func P69_MethodReturnRefMutate() int {
	h := Holder{X: own.New(1)}
	r := h.Borrow()
	h.X.Set(42)
	return r.Deref()
}

func P69_PtrArgTwoMut() int {
	x := own.New(1)
	m1 := borrowPtrMut(&x)
	m2 := borrowPtrMut(&x)
	m1.Set(10)
	m2.Set(20)
	return m1.Deref()
}

//borrow:params=ref,ref returns=ref:param:0
func P70_BadOriginField(a, b *Holder) []byte {
	return b.Buf
}

//borrow:params=ref
func P70_BadRefFieldAliasWrite(h *Holder) {
	s := h.Buf
	s[0] = 'X'
}

//borrow:params=ref returns=mut:param:0
func P70_BadUpgradeRefToMut(h *Holder) *Holder {
	return h
}

func P71_PtrToOwnDoubleDrop() int {
	x := own.New(42)
	p := &x
	p.Drop()
	v := x.Get()
	x.Drop()
	return v
}

func P71_AliasTwoAddrOfOwn() int {
	x := own.New(1)
	return aliasTwoPtrs(&x, &x)
}

func P72_TwoLimitReaders(f *os.File) error {
	lr1 := io.LimitReader(f, 8)
	lr2 := io.LimitReader(f, 8)
	var b1, b2 [8]byte
	_, err := lr1.Read(b1[:])
	if err != nil {
		return err
	}
	_, err = lr2.Read(b2[:])
	return err
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			base := d.FuncName
			if idx := strings.IndexByte(base, '$'); idx >= 0 {
				base = base[:idx]
			}
			if byFn[base] == nil {
				byFn[base] = make(map[string]int)
			}
			byFn[base][d.Code]++
		}
		for _, fnName := range []string{
			"P63_GenericFuncValDup",
			"P63_EmbeddedGenericMethodSnapshot",
			"P64_GenericCloneNilSlice",
			"P64_GenericSecondTypeParamDup",
			"P64_GenericSliceDup",
			"P65_GenericEscapesLockGuard",
			"P65_GenericConsumeMutAllowsReuse",
			"P66_NonEmptyInterfaceNoMove",
			"P66_DowncastMutTwice",
			"P66_InterfaceReturnDropsOrigin",
			"P66_WrapperReturnDropsOrigin",
			"P67_VariadicFirstAnyDangling",
			"P68_DefinedOwnCopiedTwice",
			"P68_StructWithMutNotMoved",
			"P69_MethodReturnRefMutate",
			"P69_PtrArgTwoMut",
			"P70_BadOriginField",
			"P70_BadRefFieldAliasWrite",
			"P70_BadUpgradeRefToMut",
			"P71_PtrToOwnDoubleDrop",
			"P71_AliasTwoAddrOfOwn",
			"P72_TwoLimitReaders",
		} {
			if len(byFn[fnName]) == 0 {
				t.Errorf("expected diagnostic in %s, got:%s", fnName, formatDiags(res))
			}
		}
	})

	t.Run("Run4_P73_to_P93_FalsePositives_SafeCodeAccepted", func(t *testing.T) {
		good := `package probe

import (
	"bytes"
	"os"

	"github.com/uhvesta/go-borrow/own"
)

type Service struct{ defaultVal int }
func (s *Service) Reset(g own.Mut[int]) { g.Set(s.defaultVal) }
func sumInto(g own.Mut[int], nums []int) {
	total := g.Deref()
	for _, n := range nums {
		total += n
	}
	g.Set(total)
}

func useMutAndRef(m own.Mut[int], r own.Ref[int]) own.Mut[int] {
	m.Set(m.Deref() + r.Deref())
	return m
}

type Pair struct {
	A own.Own[int]
	B own.Own[int]
}
func consumeOwn(o own.Own[int]) { o.Drop() }

type Pt struct{ X, Y int }
type Inner struct{ A, B int }
type Outer struct{ In Inner }

type Reader interface{ Deref() int }

type View struct {
	R   own.Ref[int]
	Val int
}

func P73_LenAndCapOnOwnedContainers() int {
	xs := []own.Own[int]{own.New(1)}
	n := len(xs) + cap(xs)
	m := map[int]own.Own[int]{1: own.New(3)}
	n += len(m)
	v := m[1]
	return n + xs[0].Get() + v.Get()
}

func P74_DeferTakesMutArg() int {
	x := own.New(1)
	m := x.BorrowMut()
	defer func(g own.Mut[int]) { g.Set(2) }(m)
	return 1
}

func P75_DeferInSingleBranch(cond bool) int {
	x := own.New(1)
	if cond {
		r := x.Borrow()
		defer func() { _ = r.Deref() }()
		return 1
	}
	x.Set(2)
	return x.Get()
}

func P76_LoopLocalClosedPerIteration(paths []string) error {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		_ = f.Close()
	}
	return nil
}

func P77_ClosureReadsThenDrops() int {
	x := own.New(42)
	out := 0
	f := func() {
		out = x.Get()
		x.Drop()
	}
	f()
	return out
}

func P78_ScopedGuardWithPlainSliceAndMethod(m own.Mutex[int], nums []int, svc *Service) {
	m.WithLock(func(g own.Mut[int]) {
		sumInto(g, nums)
		svc.Reset(g)
	})
}

func P79_ValidAddrIntoOwnAndMutex() int {
	v := 42
	o := own.New(&v)
	a := own.With(o.Borrow(), func(pp **int) int { return **pp })
	w := 7
	m := own.NewMutex(&w)
	b := own.WithLock(m, func(g own.Mut[*int]) int {
		return own.WithMut(g, func(pp **int) int { return **pp })
	})
	return a + b
}

func P80_ReturnMutAlongsideRef() int {
	x := own.New(1)
	y := own.New(2)
	m := useMutAndRef(x.BorrowMut(), y.Borrow())
	return m.Deref() + y.Get()
}

func P81_StringConversionCopiesBuffer() string {
	var buf bytes.Buffer
	buf.WriteString("hello")
	s := string(buf.Bytes())
	buf.WriteString(" world")
	return s
}

func P82_SpawnedGoroutineLocksSameMutex(m own.Mutex[int]) {
	m.WithLock(func(g own.Mut[int]) {
		m2 := m.Clone()
		go func() {
			m2.WithLock(func(g2 own.Mut[int]) {
				g2.Set(g2.Deref() + 1)
			})
		}()
		g.Set(10)
	})
}

func P83_DisjointFieldGoAndClosure() int {
	p := Pair{A: own.New(1), B: own.New(2)}
	go consumeOwn(p.A)
	p.B.Drop()

	q := Pair{A: own.New(3), B: own.New(4)}
	r := q.A.Borrow()
	f := func() { q.B.Set(99) }
	f()
	return r.Deref() + q.B.Get()
}

func P84_DisjointFieldReborrowThroughStruct() int {
	p := own.New(Pt{X: 1, Y: 2})
	a := own.BorrowFieldMut(p.BorrowMut(), func(pt *Pt) *int { return &pt.X })
	b := own.BorrowFieldMut(p.BorrowMut(), func(pt *Pt) *int { return &pt.Y })
	a2 := a.ReborrowMut()
	b2 := b.ReborrowMut()
	a2.Set(10)
	b2.Set(20)
	return a2.Deref() + b2.Deref()
}

func P85_OverwriteRefInLoop(xs []own.Own[int]) int {
	r := xs[0].Borrow()
	for i := 1; i < len(xs); i++ {
		r = xs[i].Borrow()
	}
	return r.Deref()
}

func P86_PartialFieldMoveThenReinitWhole() int {
	p := Pair{A: own.New(1), B: own.New(2)}
	consumeOwn(p.A)
	p = Pair{A: own.New(3), B: own.New(4)}
	return p.A.Get() + p.B.Get()
}

func P87_FailedCommaOkTypeAssertPreservesInterface() int {
	var a any = own.New(42)
	if _, ok := a.(string); ok {
		return 0
	}
	o := a.(own.Own[int])
	return o.Get()
}

func P88_InterfaceMethodThroughReadOnlyRef() int {
	x := own.New(42)
	var r Reader = x.Borrow()
	return r.Deref()
}

func P89_ScalarTypeAssertAndMapLookupFromBorrowedMap() int {
	x := own.New(1)
	m := map[string]any{"r": x.Borrow(), "n": 42}
	n, ok := m["n"].(int)
	if !ok {
		return 0
	}
	return n
}

func P90_ScalarFieldReadAndInPlaceSliceAppend() int {
	x := own.New(Pt{X: 10, Y: 20})
	v := x.BorrowMut().Ptr().X
	s := own.New([]int{1, 2})
	ms := s.BorrowMut()
	*ms.Ptr() = append(*ms.Ptr(), 3)
	return v + own.With(s.Borrow(), func(p *[]int) int { return len(*p) })
}

func P91_ReadOnlyOwnMethodValueDuringBorrow() int {
	x := own.New(42)
	r := x.Borrow()
	get := x.Get
	return get() + r.Deref()
}

func P92_SwitchFallthroughMovesOnce(n int) int {
	x := own.New(42)
	switch n {
	case 1:
		fallthrough
	case 2:
		return x.IntoInner()
	default:
		return x.IntoInner()
	}
}

func P93_AddrOfScalarFieldOnViewStruct() int {
	x := own.New(1)
	v := View{R: x.Borrow(), Val: 10}
	p := &v.Val
	*p = 20
	return *p + v.R.Deref()
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("Run5_P94_to_P104_And_Evidence_FalseNegatives", func(t *testing.T) {
		bad := `package probe

import (
	"bytes"

	"github.com/uhvesta/go-borrow/own"
)

type OwnedBox struct{ V own.Own[[]int] }
func (b OwnedBox) Consume() { b.V.Drop() }
func (b OwnedBox) Take() []int { return b.V.IntoInner() }

type HolderBuf struct {
	A own.Ref[int]
	B []byte
}

type MixedOwned struct {
	Owned    own.Own[[]int]
	Borrowed own.Ref[int]
}

type MixedInt struct {
	Owned    own.Own[int]
	Borrowed own.Ref[int]
}

func unwrapSharedRef(s own.Shared[own.Ref[int]]) own.Ref[int] { return s.Deref() }
func unwrapOwnRef(o own.Own[own.Ref[int]]) own.Ref[int]       { return o.IntoInner() }
func unwrapMixedRef(m MixedInt) own.Ref[int]                  { return m.Borrowed }

type PairOwn struct {
	A own.Own[int]
	B own.Own[int]
}

func drainTwiceGen[T any](xs []T) (T, T) {
	var a, b T
	for _, x := range xs {
		a = x
	}
	for _, x := range xs {
		b = x
	}
	return a, b
}

type WrapGen[T any] struct{ V T }

func copyWrapSliceGen[T any](dst, src []WrapGen[T]) ([]WrapGen[T], []WrapGen[T]) {
	copy(dst, src)
	return dst, src
}

type DuperIface[T any] interface{ Dup(T) (T, T) }
type DuperBox[T any] struct{}
func (DuperBox[T]) Dup(x T) (T, T) { return x, x }

func callOnOwnPtr(fn func(*own.Own[int]), p *own.Own[int]) { fn(p) }
func idSliceFn(s []int) []int { return s }

type MyMutAlias own.Mut[int]

func P94_ValueMethodDoubleDrop() {
	b := OwnedBox{V: own.New([]int{1})}
	b.Consume()
	b.Consume()
}

func P94_ValueMethodAliasSlice() int {
	b := OwnedBox{V: own.New([]int{1})}
	s1 := b.Take()
	s2 := b.Take()
	s1[0] = 42
	return s2[0]
}

func P95_StoreLocalInMutParam(dst own.Mut[own.Ref[int]]) {
	local := own.New(42)
	dst.Set(local.Borrow())
}

func P95_StoreLocalInSliceParam(dst []own.Ref[int]) {
	local := own.New(42)
	dst[0] = local.Borrow()
}

func P95_StoreLocalInMapParam(dst map[int]own.Ref[int]) {
	local := own.New(42)
	dst[0] = local.Borrow()
}

func P96_OwnSetBorrowEscape(init own.Ref[int]) own.Own[own.Ref[int]] {
	o := own.New(init)
	x := own.New(42)
	o.Set(x.Borrow())
	return o
}

func P96_OwnSetBorrowAlias(init own.Ref[int]) int {
	o := own.New(init)
	x := own.New(1)
	o.Set(x.Borrow())
	x.Set(99)
	return o.Get().Deref()
}

func P96_OwnReplaceBorrowAlias(init own.Ref[int]) int {
	o := own.New(init)
	x := own.New(1)
	_ = o.Replace(x.Borrow())
	x.Set(99)
	return o.Get().Deref()
}

func P96_LocalMutSetBorrowAlias(init own.Ref[int]) int {
	o := own.New(init)
	m := o.BorrowMut()
	x := own.New(1)
	m.Set(x.Borrow())
	x.Set(99)
	return o.Get().Deref()
}

func P97_LitBufOverwritesOrigin() int {
	x := own.New(1)
	var buf bytes.Buffer
	buf.WriteString("hi")
	b := buf.Bytes()
	h := HolderBuf{A: x.Borrow(), B: b}
	x.Set(99)
	return h.A.Deref() + len(h.B)
}

func P97_LitBufEscapesLocalBorrow(buf *bytes.Buffer) HolderBuf {
	x := own.New(42)
	b := buf.Bytes()
	return HolderBuf{A: x.Borrow(), B: b}
}

func P98_OwnNewMixedDup() int {
	y := own.New(1)
	m := MixedOwned{Owned: own.New([]int{1}), Borrowed: y.Borrow()}
	o1 := own.New(m)
	o2 := own.New(m)
	m1 := o1.IntoInner()
	m2 := o2.IntoInner()
	s1 := m1.Owned.IntoInner()
	s2 := m2.Owned.IntoInner()
	s1[0] = 42
	return s2[0]
}

func P98_OwnNewOwnOfRefDup() {
	x := own.New(1)
	o := own.New(x.Borrow())
	a := own.New(o)
	b := own.New(o)
	a.Drop()
	b.Drop()
}

func P99_UnwrapSharedEscape() own.Ref[int] {
	x := own.New(42)
	s := own.NewShared(x.Borrow())
	return unwrapSharedRef(s)
}

func P99_UnwrapSharedMutate() int {
	x := own.New(1)
	s := own.NewShared(x.Borrow())
	r := unwrapSharedRef(s)
	x.Set(99)
	return r.Deref()
}

func P99_UnwrapOwnEscape() own.Ref[int] {
	x := own.New(42)
	o := own.New(x.Borrow())
	return unwrapOwnRef(o)
}

func P99_UnwrapMixedMutate() int {
	x := own.New(1)
	m := MixedInt{Owned: own.New(2), Borrowed: x.Borrow()}
	r := unwrapMixedRef(m)
	x.Set(99)
	return r.Deref()
}

func P100_LoopStorageDeadKillsLoanClosure() int {
	var r own.Ref[int]
	var set func(int)
	for i := 0; i < 1; i++ {
		x := own.New(1)
		r = x.Borrow()
		set = func(v int) { x.Set(v) }
	}
	set(99)
	return r.Deref()
}

func P100_LoopStorageDeadKillsLoanMethodVal() int {
	var r own.Ref[int]
	var set func(int)
	for i := 0; i < 1; i++ {
		x := own.New(1)
		r = x.Borrow()
		set = x.Set
	}
	set(99)
	return r.Deref()
}

func P100_LoopStorageDeadDropWhileBorrowed() int {
	var r own.Ref[int]
	var drop func()
	for i := 0; i < 1; i++ {
		x := own.New(42)
		r = x.Borrow()
		drop = x.Drop
	}
	drop()
	return r.Deref()
}

func P101_DeferFieldDoubleDrop() {
	p := PairOwn{A: own.New(1), B: own.New(2)}
	defer p.A.Drop()
	p.A.Drop()
	p.B.Drop()
}

func P101_DeferFieldThenReturn() own.Own[int] {
	p := PairOwn{A: own.New(1), B: own.New(2)}
	defer p.A.Drop()
	p.B.Drop()
	return p.A
}

func P101_DeferConditionalDrop(cond bool) {
	x := own.New(1)
	defer func() {
		if cond {
			x.Drop()
		}
	}()
	x.Drop()
}

func P101_DeferPtrRecvReassignDoubleDrop() {
	x := own.New(1)
	defer x.Drop()
	x = own.New(42)
	x.Drop()
}

func P101_DeferNamedClosureMutatesMoved() own.Mutex[own.Own[[]int]] {
	x := own.New([]int{1})
	f := func() { own.WithMutDo(x.BorrowMut(), func(p *[]int) { (*p)[0] = 99 }) }
	defer f()
	return own.NewMutex(x)
}

func P101_DeferNamedClosureNamedReturn() (r own.Ref[int]) {
	x := own.New(42)
	f := func() { r = x.Borrow() }
	defer f()
	return
}

func P102_EscapeMutClosureAndOwner() (func(int), own.Own[[]int]) {
	x := own.New([]int{1})
	f := func(v int) { own.WithMutDo(x.BorrowMut(), func(p *[]int) { (*p)[0] = v }) }
	return f, x
}

func P102_EscapeMutClosureAfterDrop() func(int) {
	x := own.New(1)
	f := func(v int) { x.Set(v) }
	x.Drop()
	return f
}

func P102_SendMutClosureOverChan(ch chan func(int)) own.Own[[]int] {
	x := own.New([]int{1})
	f := func(v int) { own.WithMutDo(x.BorrowMut(), func(p *[]int) { (*p)[0] = v }) }
	ch <- f
	return x
}

var p102GlobalFn func(int)

func P102_StoreMutClosureInGlobal() own.Own[[]int] {
	x := own.New([]int{1})
	p102GlobalFn = func(v int) { own.WithMutDo(x.BorrowMut(), func(p *[]int) { (*p)[0] = v }) }
	return x
}

func P103_GenericRangeDup() {
	xs := []own.Own[[]int]{own.New([]int{1})}
	a, b := drainTwiceGen(xs)
	a.Drop()
	b.Drop()
}

func P103_GenericCopyWrapDup() {
	src := []WrapGen[own.Own[[]int]]{{V: own.New([]int{1})}}
	dst := make([]WrapGen[own.Own[[]int]], 1)
	dst, src = copyWrapSliceGen(dst, src)
	src[0].V.Drop()
	dst[0].V.Drop()
}

func P103_GenericInterfaceDup() {
	var d DuperIface[own.Own[[]int]] = DuperBox[own.Own[[]int]]{}
	a, b := d.Dup(own.New([]int{1}))
	a.Drop()
	b.Drop()
}

func P104_DropParamPtr(p *own.Own[[]int]) {
	p.Drop()
}

func P104_IntoInnerParamPtr(p *own.Own[[]int]) []int {
	return p.IntoInner()
}

func P104_WithMutDoDropsInnerOwn(m own.Mutex[own.Own[[]int]]) {
	m.WithLock(func(g own.Mut[own.Own[[]int]]) {
		own.WithMutDo(g, func(p *own.Own[[]int]) {
			p.Drop()
		})
	})
}

func EV_P44_PassedMethodExprDoubleDrop() int {
	x := own.New(42)
	callOnOwnPtr((*own.Own[int]).Drop, &x)
	return x.Get()
}

func EV_P45_CloneNamedFuncAlias() int {
	x := own.New([]int{1})
	y := own.Clone(x.Borrow(), idSliceFn)
	own.WithMutDo(y.BorrowMut(), func(p *[]int) { (*p)[0] = 88 })
	return own.With(x.Borrow(), func(p *[]int) int { return (*p)[0] })
}

func EV_P68_DefinedMutParamDup(m MyMutAlias) int {
	a := m
	b := m
	own.Mut[int](a).Set(1)
	own.Mut[int](b).Set(2)
	return own.Mut[int](a).Deref()
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			base := d.FuncName
			if idx := strings.IndexByte(base, '$'); idx >= 0 {
				base = base[:idx]
			}
			if byFn[base] == nil {
				byFn[base] = make(map[string]int)
			}
			byFn[base][d.Code]++
		}
		for _, fnName := range []string{
			"P94_ValueMethodDoubleDrop",
			"P94_ValueMethodAliasSlice",
			"P95_StoreLocalInMutParam",
			"P95_StoreLocalInSliceParam",
			"P95_StoreLocalInMapParam",
			"P96_OwnSetBorrowEscape",
			"P96_OwnSetBorrowAlias",
			"P96_OwnReplaceBorrowAlias",
			"P96_LocalMutSetBorrowAlias",
			"P97_LitBufOverwritesOrigin",
			"P97_LitBufEscapesLocalBorrow",
			"P98_OwnNewMixedDup",
			"P98_OwnNewOwnOfRefDup",
			"P99_UnwrapSharedEscape",
			"P99_UnwrapSharedMutate",
			"P99_UnwrapOwnEscape",
			"P99_UnwrapMixedMutate",
			"P100_LoopStorageDeadKillsLoanClosure",
			"P100_LoopStorageDeadKillsLoanMethodVal",
			"P100_LoopStorageDeadDropWhileBorrowed",
			"P101_DeferFieldDoubleDrop",
			"P101_DeferFieldThenReturn",
			"P101_DeferConditionalDrop",
			"P101_DeferPtrRecvReassignDoubleDrop",
			"P101_DeferNamedClosureMutatesMoved",
			"P101_DeferNamedClosureNamedReturn",
			"P102_EscapeMutClosureAndOwner",
			"P102_EscapeMutClosureAfterDrop",
			"P102_SendMutClosureOverChan",
			"P102_StoreMutClosureInGlobal",
			"P103_GenericRangeDup",
			"P103_GenericCopyWrapDup",
			"P103_GenericInterfaceDup",
			"P104_DropParamPtr",
			"P104_IntoInnerParamPtr",
			"P104_WithMutDoDropsInnerOwn",
			"EV_P44_PassedMethodExprDoubleDrop",
			"EV_P45_CloneNamedFuncAlias",
			"EV_P68_DefinedMutParamDup",
		} {
			if len(byFn[fnName]) == 0 {
				t.Errorf("expected diagnostic in %s, got:%s", fnName, formatDiags(res))
			}
		}
	})

	t.Run("Run5_P105_to_P111_FalsePositives_SafeCodeAccepted", func(t *testing.T) {
		good := `package probe

import (
	"slices"

	"github.com/uhvesta/go-borrow/own"
)

type NodeInt struct{ P *int }

type ViewRef struct {
	R   own.Ref[int]
	Val int
}

type MixedSafe struct {
	Owned    own.Own[int]
	Borrowed own.Ref[int]
}

func consumeOwnInt(o own.Own[int]) { o.Drop() }

type Doc struct{ Tags []string }

func P105_StoreAddrOfLocalIntInStructAndSlice() int {
	y := 2
	p := &y
	n := NodeInt{P: p}
	z := 3
	q := &z
	ps := []*int{q}
	return *n.P + *ps[0]
}

func P106_ReplaceRefViaPtr(dst *own.Ref[int], r own.Ref[int]) {
	*dst = r
}

func P106_ReplaceRefFieldViaStructPtr(v *ViewRef, r own.Ref[int]) {
	v.R = r
}

func P107_ReturnOwnedFieldFromMixed() own.Own[int] {
	y := own.New(1)
	m := MixedSafe{Owned: own.New(42), Borrowed: y.Borrow()}
	return m.Owned
}

func P107_SpawnOwnedFieldFromMixed() int {
	y := own.New(1)
	m := MixedSafe{Owned: own.New(42), Borrowed: y.Borrow()}
	go consumeOwnInt(m.Owned)
	return m.Borrowed.Deref()
}

func P108_ReinitWithClone() int {
	x := own.New(42)
	y := own.New(1)
	y.Drop()
	y = own.Clone(x.Borrow(), nil)
	a := y.Get()

	sx := own.New([]int{42})
	sy := own.New([]int{1})
	sy.Drop()
	sy = own.Clone(sx.Borrow(), func(s []int) []int { return append([]int(nil), s...) })
	b := own.With(sy.Borrow(), func(p *[]int) int { return (*p)[0] })
	return a + b
}

func P109_CloneWithSlicesCloneAndFieldUpdate(doc own.Own[Doc], x own.Own[[]int]) (own.Own[Doc], own.Own[[]int], own.Own[Doc]) {
	r := doc.Borrow()
	cp1 := own.Clone(r, func(d Doc) Doc {
		d.Tags = slices.Clone(d.Tags)
		return d
	})
	cp2 := own.Clone(x.Borrow(), func(s []int) []int {
		return slices.Clone(s)
	})
	cp3 := own.Clone(doc.Borrow(), func(d Doc) Doc {
		d.Tags = append([]string(nil), d.Tags...)
		return d
	})
	doc.Set(Doc{})
	return cp1, cp2, cp3
}

func P110_RefReborrowDeref(r own.Ref[int]) own.Ref[int] {
	h := own.New(r)
	rr := h.Borrow()
	rr2 := rr.Reborrow()
	r2 := rr2.Deref()
	h.Drop()
	return r2
}

func P111_SelfAppendIndexedSliceAndMap() int {
	s := [][]own.Own[int]{{own.New(1)}}
	s[0] = append(s[0], own.New(2))
	m := map[string][]own.Own[int]{"a": {own.New(1)}}
	m["a"] = append(m["a"], own.New(2))
	return len(s[0]) + len(m["a"])
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})

	t.Run("Run6_P112_to_P127_FalseNegatives", func(t *testing.T) {
		bad := `package probe

import (
	"bytes"
	"io"

	"github.com/uhvesta/go-borrow/own"
)

type WrapOwn struct{ own.Own[[]int] }
type Mutator interface{ Mut() }
type SliceBox struct{ S []int }
func (b SliceBox) Mut() { b.S[0] = 99 }

var globalOwn = own.New([]int{1})
var globalRef any
var globalIntSlice []int
var globalInitDup = func() int {
	x := own.New([]int{1})
	y := x
	z := x
	y.Drop()
	z.Drop()
	return 0
}()

type InnerWrap[T any] struct{ V T }
type OuterWrap[T any] struct{ In InnerWrap[T] }
func outerDup[T any](w OuterWrap[T]) (OuterWrap[T], OuterWrap[T]) { return w, w }
func storeDirectGen[T any](v T) { globalRef = v }
func derefPtrGen[T any](p *T) (T, T) { return *p, *p }
func anyBoxDupGen[T any](x T) (any, any) { return x, x }

func P112_NewExprCopiesOwn() {
	x := own.New([]int{1})
	p := new(x)
	p.Drop()
	x.Drop()
}

func P113_EmbeddedOwnDoubleDrop() {
	w := WrapOwn{Own: own.New([]int{1})}
	w.Drop()
	w.Drop()
}

func P114_InterfaceMethodThroughWithReadOnly() int {
	x := own.New(SliceBox{S: []int{1}})
	return own.With(x.Borrow(), func(p *SliceBox) int {
		var m Mutator = *p
		m.Mut()
		return 0
	})
}

func P115_GlobalOwnDoubleMove() {
	a := globalOwn
	b := globalOwn
	a.Drop()
	b.Drop()
}

func P117_GlobalBorrowEscape() {
	x := own.New(1)
	globalRef = x.Borrow()
	x.Drop()
}

func P118_TransitiveCompositeDup() {
	w := OuterWrap[own.Own[[]int]]{In: InnerWrap[own.Own[[]int]]{V: own.New([]int{1})}}
	a, b := outerDup(w)
	a.In.V.Drop()
	b.In.V.Drop()
}

func P119_GenericStaticClosureCapture() {
	x := own.New(1)
	r := x.Borrow()
	fn := func() int { return r.Deref() }
	storeDirectGen(fn)
	x.Drop()
}

func P120_GenericPtrDerefDup() {
	x := own.New([]int{1})
	a, b := derefPtrGen(&x)
	a.Drop()
	b.Drop()
}

func P121_GenericAnyBoxDup() {
	a, b := anyBoxDupGen(own.New([]int{1}))
	_, _ = a, b
}

func P123_NestedClosureHidesDrop() {
	x := own.New(1)
	outer := func() {
		inner := func() { x.Drop() }
		inner()
	}
	outer()
	x.Drop()
}

func P124_ClosureReturnsBorrowDangles() int {
	x := own.New(1)
	r := x.Borrow()
	f := func() own.Ref[int] { return r }
	r2 := f()
	x.Set(99)
	return r2.Deref()
}

func P125_MethodValOwnIntoInnerTwice() int {
	x := own.New(1)
	into := x.IntoInner
	a := into()
	b := into()
	return a + b
}

func P126_BranchOverwriteClosure(cond bool) {
	x := own.New(1)
	var f func()
	if cond {
		f = func() { x.Drop() }
	} else {
		f = func() {}
	}
	f()
	x.Drop()
}

func P127_RangeFuncYieldsBorrowMutated() int {
	x := own.New(1)
	it := func(yield func(own.Ref[int]) bool) {
		yield(x.Borrow())
	}
	for r := range it {
		x.Set(99)
		return r.Deref()
	}
	return 0
}

func P127b_RangeFuncReturnWhileActive() int {
	x := own.New(1)
	it := func(yield func(int) bool) {
		r := x.Borrow()
		if !yield(1) {
			_ = r.Deref()
		}
	}
	for range it {
		x.Drop()
		return 1
	}
	return 0
}

func P145_StdlibAliasingSchemas() byte {
	buf := bytes.NewBufferString("abcdef")
	_ = io.Discard
	s := buf.Next(3)
	buf.Reset()
	return s[0]
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			base := d.FuncName
			if idx := strings.Index(base, "$closure"); idx >= 0 {
				base = base[:idx]
			}
			if byFn[base] == nil {
				byFn[base] = make(map[string]int)
			}
			byFn[base][d.Code]++
		}
		for _, fnName := range []string{
			"$pkg_init",
			"P112_NewExprCopiesOwn",
			"P113_EmbeddedOwnDoubleDrop",
			"P114_InterfaceMethodThroughWithReadOnly",
			"P115_GlobalOwnDoubleMove",
			"P117_GlobalBorrowEscape",
			"P118_TransitiveCompositeDup",
			"P119_GenericStaticClosureCapture",
			"P120_GenericPtrDerefDup",
			"P121_GenericAnyBoxDup",
			"P123_NestedClosureHidesDrop",
			"P124_ClosureReturnsBorrowDangles",
			"P125_MethodValOwnIntoInnerTwice",
			"P126_BranchOverwriteClosure",
			"P127_RangeFuncYieldsBorrowMutated",
			"P127b_RangeFuncReturnWhileActive",
			"P145_StdlibAliasingSchemas",
		} {
			if len(byFn[fnName]) == 0 {
				t.Errorf("expected diagnostic in %s, got:%s", fnName, formatDiags(res))
			}
		}
	})

	t.Run("Run6_P128_to_P146_FalseNegatives", func(t *testing.T) {
		bad := `package probe

import (
	"bytes"

	"github.com/uhvesta/go-borrow/own"
)

type RefHolder struct{ R own.Ref[int] }
type RefBox struct{ R own.Ref[int] }
type Pair struct{ A, B int }
type ValHolder struct{ S []int }
type Counter struct{ V int }
func (c *Counter) Inc() { c.V++ }
type Box struct {
	Val int
	Buf []byte
}
type TwoBufs struct{ A, B []byte }

func readRef(r own.Ref[int]) int { return r.Deref() }
func consumeOwn(x own.Own[int])  { x.Drop() }
func mutateSlice(s []int)        { s[0] = 99 }
func unannotatedId(p *Box) *Box  { return p }
func pickRef(a, b own.Ref[int]) own.Ref[int] { return a }
func returnGuard(g own.Mut[int]) own.Mut[int] { return g }

//borrow:params=mut
func mutOne(m own.Mut[int]) { m.Set(9) }

func P128_TopLevelLockReturnGuard(m own.Mutex[int]) own.Mut[int] {
	return own.WithLock(m, returnGuard)
}

func P129_DeferParamEscapesGuard(m own.Mutex[int]) own.Mut[int] {
	var leaked own.Mut[int]
	m.WithLock(func(g own.Mut[int]) {
		defer func(x own.Mut[int]) { leaked = x }(g)
	})
	return leaked
}

func P130_TypeAssertEscapesGuard(m own.Mutex[int]) own.Mut[int] {
	var leaked own.Mut[int]
	m.WithLock(func(g own.Mut[int]) {
		var a any = g
		g2 := a.(own.Mut[int])
		leaked = g2
	})
	return leaked
}

func P131_SubsliceMutateReadOnly() int {
	x := own.New([]int{1, 2, 3})
	return own.With(x.Borrow(), func(p *[]int) int {
		clear((*p)[:1])
		return 0
	})
}

func P132_MutexClosureIntakeEscapesBorrow() {
	x := own.New(1)
	r := x.Borrow()
	m := own.NewMutex(func() int { return r.Deref() })
	_ = m
	x.Drop()
}

func P133_BorrowFieldInnerOrigin() int {
	x := own.New(1)
	h := own.New(RefHolder{R: x.Borrow()})
	fr := own.BorrowField(h.Borrow(), func(p *RefHolder) *own.Ref[int] { return &p.R })
	x.Set(99)
	return fr.Deref().Deref()
}

func P134_ReborrowOrderPreservesExisting() int {
	x := own.New(1)
	y := own.New(2)
	r := x.Borrow()
	r2 := y.Borrow()
	r = pickRef(r2, r)
	x.Set(99)
	return r.Deref()
}

func P135_MutPtrMethodOnOwnEscape() {
	x := own.New(own.New(1))
	m := x.BorrowMut()
	m.Ptr().Drop()
}

func P136_BorrowFieldIndexMovesOwn() int {
	x := own.New(0)
	xs := []own.Own[Pair]{own.New(Pair{A: 1, B: 2})}
	idx := func(o own.Own[int]) int { return o.IntoInner() }
	_ = own.BorrowField(xs[idx(x)].Borrow(), func(p *Pair) *int { return &p.A })
	return x.Get()
}

func P137_OwnNewInlineCompositeRef() int {
	a := own.New(1)
	b := own.New(2)
	w := own.New(struct{ R1, R2 own.Ref[int] }{R1: a.Borrow(), R2: b.Borrow()})
	a.Set(99)
	return w.Get().R1.Deref()
}

func P138_MapKeyOwnedMove() {
	k := own.New(1)
	m := map[own.Own[int]]int{}
	m[k] = 1
	k.Drop()
}

func P139_AddrCompositeRefEscape() int {
	x := own.New(1)
	p := &RefBox{R: x.Borrow()}
	x.Set(99)
	return p.R.Deref()
}

func P140_SwitchBreakAndPanicDeferBorrow(cond bool) int {
	x := own.New(1)
	r := x.Borrow()
	switch cond {
	case true:
		defer readRef(r)
		break
	}
	x.Set(99)
	return x.Get()
}

func P141_DeferLIFOAndDoubleConsume() (seen int) {
	x := own.New(1)
	defer x.Drop()
	r := x.Borrow()
	defer func() { seen = r.Deref() }()
	defer func() { x.Set(99) }()
	return 0
}

func P141b_DeferSchemaMutSingle() {
	x := own.New(1)
	m := x.BorrowMut()
	defer mutOne(m)
	x.Set(2)
	x.Drop()
}

func P142_InlineWrapperChanEscape(ch chan own.Shared[own.Ref[int]]) {
	x := own.New(1)
	defer x.Drop()
	ch <- own.NewShared(x.Borrow())
	x.Set(2)
}

func P143_GoValueMethodRace() int {
	var c Counter
	go c.Inc()
	return c.V
}

//borrow:params=ref,ref returns=ref:param:0
func P144_BadReturnFieldAddr(a, b *Box) *int {
	return &b.Val
}

//borrow:params=ref,ref returns=ref:param:0
func P144_BadReturnViaHelper(a, b *Box) *Box {
	return unannotatedId(b)
}

//borrow:params=ref
func P144_BadRefCallsUnannotatedMut(s []int) {
	mutateSlice(s)
}

func P144_StdlibProjFieldEraseOrigin() byte {
	b1 := bytes.NewBufferString("aaa")
	b2 := bytes.NewBufferString("bbb")
	var p TwoBufs
	p.A = b1.Bytes()
	p.B = b2.Bytes()
	b1.Reset()
	return p.A[0] + p.B[0]
}
`
		res := checkSource(t, bad, borrowck.Options{StrictDrops: true})
		byFn := make(map[string]map[string]int)
		for _, d := range res.diags {
			base := d.FuncName
			if idx := strings.IndexByte(base, '$'); idx >= 0 {
				base = base[:idx]
			}
			if byFn[base] == nil {
				byFn[base] = make(map[string]int)
			}
			byFn[base][d.Code]++
		}
		for _, fnName := range []string{
			"P128_TopLevelLockReturnGuard",
			"P129_DeferParamEscapesGuard",
			"P130_TypeAssertEscapesGuard",
			"P131_SubsliceMutateReadOnly",
			"P132_MutexClosureIntakeEscapesBorrow",
			"P133_BorrowFieldInnerOrigin",
			"P134_ReborrowOrderPreservesExisting",
			"P135_MutPtrMethodOnOwnEscape",
			"P136_BorrowFieldIndexMovesOwn",
			"P137_OwnNewInlineCompositeRef",
			"P138_MapKeyOwnedMove",
			"P139_AddrCompositeRefEscape",
			"P140_SwitchBreakAndPanicDeferBorrow",
			"P141_DeferLIFOAndDoubleConsume",
			"P141b_DeferSchemaMutSingle",
			"P142_InlineWrapperChanEscape",
			"P143_GoValueMethodRace",
			"P144_BadReturnFieldAddr",
			"P144_BadReturnViaHelper",
			"P144_BadRefCallsUnannotatedMut",
			"P144_StdlibProjFieldEraseOrigin",
		} {
			if len(byFn[fnName]) == 0 {
				t.Errorf("expected diagnostic in %s, got:%s", fnName, formatDiags(res))
			}
		}
	})

	t.Run("Run6_P147_to_P169_FalsePositives_SafeCodeAccepted", func(t *testing.T) {
		good := `package probe

import (
	"context"
	"io"

	"github.com/uhvesta/go-borrow/own"
)

type PairOwn struct {
	A own.Own[int]
	B own.Own[int]
}

type PairInt struct {
	A int
	B int
}

type MixedRef struct {
	O own.Own[int]
	R own.Ref[int]
}

type RefWrap struct{ R own.Ref[int] }

type CounterVal struct{ N int }
func (c *CounterVal) Sum() int { return c.N }

var globalLogTag any
func logAndInc[A any](tag A, g own.Mut[int]) {
	globalLogTag = tag
	g.Set(g.Deref() + 1)
}
func withCtx(ctx context.Context, g own.Mut[int]) { _ = ctx; g.Set(1) }
func dupRef[T any](r own.Ref[T]) (own.Ref[T], own.Ref[T]) { return r, r }
func reinitNested[T any](p struct{ V T }, fresh T) struct{ V T } {
	_ = p.V
	p.V = fresh
	return p
}
func callSet(f func(int)) { f(1) }
func readRef(r own.Ref[int]) int { return r.Deref() }
func notifyScalar(v int) { _ = v }

//borrow:params=mut,ref
func mutTwo(m own.Mut[int], r own.Ref[int]) { m.Set(r.Deref()) }

func P147_MoveFieldThenBorrowSibling() int {
	p := PairOwn{A: own.New(1), B: own.New(2)}
	a := p.A
	a.Drop()
	r := p.B.Borrow()
	return r.Deref()
}

func P149_DupRefOnOwn() int {
	x := own.New(own.New(42))
	r1, r2 := dupRef(x.Borrow())
	v := own.With(r1, func(p *own.Own[int]) int { return p.Get() }) +
		own.With(r2, func(p *own.Own[int]) int { return p.Get() })
	inner := x.IntoInner()
	inner.Drop()
	return v
}

func P150_ReinitNestedGeneric() int {
	w := reinitNested(struct{ V own.Own[int] }{V: own.New(1)}, own.New(2))
	return w.V.IntoInner()
}

func P151_MultiTypeParamStaticGuard(ctx context.Context, m own.Mutex[int]) {
	m.WithLock(func(g own.Mut[int]) {
		logAndInc("tag", g)
		withCtx(ctx, g)
	})
}

func P152_AnyReassignKindNotSticky() int {
	var a any = own.New(1)
	o := a.(own.Own[int])
	o.Drop()
	a = 42
	b := a
	return a.(int) + b.(int)
}

func P153_TypeAssertCopyDoesNotMoveAny() int {
	var a any = 7
	n := a.(int)
	return n + a.(int)
}

func P154_MutMethodValTwice() int {
	x := own.New(1)
	m := x.BorrowMut()
	set := m.Set
	callSet(set)
	callSet(set)
	return x.Get()
}

func P155_ReassignFuncInBranch(cond bool) {
	x := own.New(1)
	f := func() { x.Drop() }
	if cond {
		f = func() {}
		f()
		x.Drop()
		return
	}
	f()
}

func P156_ClosureReturnsLocalBorrow(x own.Own[int]) int {
	f := func() int {
		r := x.Borrow()
		return r.Deref()
	}
	return f()
}

func P157_RangeFuncYieldsFreshOwn() int {
	it := func(yield func(own.Own[int]) bool) {
		yield(own.New(42))
	}
	for o := range it {
		return o.IntoInner()
	}
	return 0
}

func P158_GoAndSendCopiedScalarFromLock(m own.Mutex[int], ch chan int) {
	m.WithLock(func(g own.Mut[int]) {
		go notifyScalar(g.Deref())
		ch <- g.Deref()
	})
}

func P159_SharedHandleCloneInWith(m own.Mutex[own.Shared[int]]) own.Shared[int] {
	return own.WithLock(m, func(g own.Mut[own.Shared[int]]) own.Shared[int] {
		return g.Deref().Clone()
	})
}

func P160_MutexAliasReassigned(m1, m2 own.Mutex[int]) int {
	a := m1
	a = m2
	return own.WithLock(m1, func(g1 own.Mut[int]) int {
		return own.WithLock(a, func(g2 own.Mut[int]) int {
			return g1.Deref() + g2.Deref()
		})
	})
}

func P161_AnyContainerHoldsRef() int {
	x := own.New(1)
	xs := []any{x.Borrow()}
	xs[0] = 2
	return len(xs)
}

func P162_MixedRefProjectedAssign() int {
	x := own.New(1)
	m := MixedRef{O: own.New(2), R: x.Borrow()}
	var dst RefWrap
	dst.R = m.R
	return dst.R.Deref() + m.O.IntoInner()
}

func P163_ProjDerefDisjointFields() int {
	x := own.New(PairInt{A: 1, B: 2})
	m := x.BorrowMut()
	a := own.BorrowFieldMut(m, func(p *PairInt) *int { return &(*p).A })
	b := own.BorrowFieldMut(m, func(p *PairInt) *int { return &(*p).B })
	a.Set(10)
	b.Set(20)
	return a.Deref() + b.Deref()
}

func P164_ReturnMutPtrScalarMethod() int {
	x := own.New(CounterVal{N: 5})
	m := x.BorrowMut()
	return m.Ptr().Sum()
}

func P165_EarlyReturnLoopAndNamedOwn(cond bool) (r own.Own[int]) {
	x := own.New(1)
	rb := x.Borrow()
	for cond {
		defer readRef(rb)
		return own.New(2)
	}
	x.Set(3)
	defer func() { r = x }()
	return
}

func P166_LoopLocalContinue(cond bool) {
	for i := 0; i < 3; i++ {
		x := own.New(i)
		if cond {
			go func() { _ = x.Get() }()
			continue
		}
		x.Drop()
	}
}

func P167_SelectAndCommaOkReinitField(ch <-chan own.Own[int], a any) int {
	p := PairOwn{A: own.New(1), B: own.New(2)}
	p.A.Drop()
	select {
	case p.A = <-ch:
	}
	p.A.Drop()
	var ok bool
	p.A, ok = a.(own.Own[int])
	if ok {
		return p.A.IntoInner() + p.B.IntoInner()
	}
	return p.B.IntoInner()
}

//borrow:params=mut,mut
func P168_DeferSchemaMutTwoAndIoCopy(dst io.Writer, src io.Reader) {
	x := own.New(1)
	defer x.Drop()
	y := own.New(2)
	defer y.Drop()
	m := x.BorrowMut()
	r := y.Borrow()
	defer mutTwo(m, r)
	defer io.Copy(dst, src)
}

func P169_IoCopyDoesNotMoveReaders(dst io.Writer, src io.Reader) (int64, error) {
	n1, err := io.Copy(dst, src)
	if err != nil {
		return n1, err
	}
	return io.Copy(dst, src)
}
`
		assertNoDiags(t, checkSource(t, good, borrowck.Options{StrictDrops: true}))
	})
}


