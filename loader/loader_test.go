package loader

import (
	"go/token"
	"path/filepath"
	"testing"
)

func TestLoadSourceStdlib(t *testing.T) {
	const src = `package sample

import (
	"bytes"
	"fmt"
	"os"
)

func Greet(name string) (string, error) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "hello, %s (pid=%d)", name, os.Getpid())
	return buf.String(), nil
}
`

	fset := token.NewFileSet()
	lp, err := LoadSource(fset, "sample", "sample.go", src, "..")
	if err != nil {
		t.Fatalf("LoadSource failed: %v", err)
	}

	if lp.Name != "sample" {
		t.Errorf("expected package name %q, got %q", "sample", lp.Name)
	}
	if lp.Fset != fset {
		t.Errorf("expected shared FileSet to be preserved")
	}
	if len(lp.Files) != 1 {
		t.Fatalf("expected 1 AST file, got %d", len(lp.Files))
	}
	if lp.Pkg == nil || lp.Info == nil {
		t.Fatalf("expected non-nil Pkg and Info")
	}
	if lp.Pkg.Scope().Lookup("Greet") == nil {
		t.Errorf("expected Greet function in package scope")
	}
	if len(lp.Info.Types) == 0 || len(lp.Info.Defs) == 0 || len(lp.Info.Uses) == 0 || len(lp.Info.Selections) == 0 {
		t.Errorf("expected populated Types/Defs/Uses/Selections in Info")
	}
}

func TestLoadSourceWithWorkspaceOwnAndGenerics(t *testing.T) {
	const src = `package sample

import (
	"fmt"
	"github.com/uhvesta/go-borrow/own"
)

func UseOwn() string {
	o := own.New(42)
	r := o.Borrow()
	m := o.BorrowMut()
	_ = m
	return fmt.Sprintf("%d", r.Deref())
}
`

	workspaceDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve workspace dir: %v", err)
	}

	lp, err := LoadSource(nil, "sample", "use_own.go", src, workspaceDir)
	if err != nil {
		t.Fatalf("LoadSource with workspace own package failed: %v", err)
	}

	if lp.Pkg.Scope().Lookup("UseOwn") == nil {
		t.Errorf("expected UseOwn function in package scope")
	}
	if len(lp.Info.Instances) == 0 {
		t.Errorf("expected generic Instances to be recorded in Info")
	}
}

func TestLoadPackagesIR(t *testing.T) {
	rootDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve root dir: %v", err)
	}

	pkgs, err := LoadPackages(rootDir, []string{"github.com/uhvesta/go-borrow/ir"})
	if err != nil {
		t.Fatalf("LoadPackages failed: %v", err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("expected 1 loaded package, got %d", len(pkgs))
	}

	lp := pkgs[0]
	if lp.ImportPath != "github.com/uhvesta/go-borrow/ir" {
		t.Errorf("expected ImportPath %q, got %q", "github.com/uhvesta/go-borrow/ir", lp.ImportPath)
	}
	if lp.Name != "ir" {
		t.Errorf("expected Name %q, got %q", "ir", lp.Name)
	}
	if len(lp.Files) == 0 {
		t.Errorf("expected at least one AST file")
	}
	if lp.Pkg == nil || lp.Info == nil {
		t.Fatalf("expected non-nil Pkg and Info")
	}
	if len(lp.Info.Types) == 0 || len(lp.Info.Defs) == 0 || len(lp.Info.Uses) == 0 || len(lp.Info.Scopes) == 0 {
		t.Errorf("expected populated Info maps for ir package")
	}
}

func TestLoadPackagesWildcard(t *testing.T) {
	rootDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve root dir: %v", err)
	}

	pkgs, err := LoadPackages(rootDir, []string{"./..."})
	if err != nil {
		t.Fatalf("LoadPackages(./...) failed: %v", err)
	}
	if len(pkgs) < 2 {
		t.Fatalf("expected at least 2 packages from ./..., got %d", len(pkgs))
	}

	found := make(map[string]bool)
	for _, p := range pkgs {
		found[p.ImportPath] = true
	}
	for _, want := range []string{
		"github.com/uhvesta/go-borrow/ir",
		"github.com/uhvesta/go-borrow/own",
		"github.com/uhvesta/go-borrow/loader",
	} {
		if !found[want] {
			t.Errorf("expected package %q in loaded packages, got %v", want, found)
		}
	}
}
