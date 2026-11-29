package loader

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadManifestWithoutGoList(t *testing.T) {
	// Prepare a tiny dependency package and a target package, compile the dep
	// and stdlib exports up front using the test Go binary, and then verify
	// LoadManifest type-checks the target and extracts Tier-2 dep directives
	// with GO_BORROW_GO_BIN set to a nonexistent path (proving `go list` is
	// never invoked).
	tmp := t.TempDir()
	goBin := goBinary()

	depDir := filepath.Join(tmp, "dep")
	appDir := filepath.Join(tmp, "app")
	stdlibDir := filepath.Join(tmp, "stdlib_exports")
	for _, d := range []string{depDir, appDir, stdlibDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module example.org/manifesttest\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	depSrc := filepath.Join(depDir, "dep.go")
	if err := os.WriteFile(depSrc, []byte(`package dep

//borrow:owned,must_drop,drop=Close
type Handle struct{}

func Open() *Handle { return &Handle{} }

//borrow:receiver=move
func (h *Handle) Close() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	appSrc := filepath.Join(appDir, "app.go")
	if err := os.WriteFile(appSrc, []byte(`package app

import (
	"fmt"
	"example.org/manifesttest/dep"
)

func Run() string {
	h := dep.Open()
	h.Close()
	return fmt.Sprintf("ok")
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Use `go list -deps -export -json` ONLY in test setup to obtain real
	// pre-compiled gc export files (simulating rules_go's .x and stdlib .a).
	cmd := exec.Command(goBin, "list", "-deps", "-export", "-json", "./app")
	cmd.Dir = tmp
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("test setup go list -export failed: %v", err)
	}

	dec := json.NewDecoder(strings.NewReader(string(out)))
	var depExport string
	for dec.More() {
		var p goListPackage
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode setup go list: %v", err)
		}
		if p.Export == "" {
			continue
		}
		if p.ImportPath == "example.org/manifesttest/dep" {
			depExport = p.Export
		} else if p.Standard {
			dst := filepath.Join(stdlibDir, filepath.FromSlash(p.ImportPath)+".a")
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(p.Export)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if depExport == "" {
		t.Fatal("test setup did not produce export file for dep")
	}

	manifest := Manifest{
		Target: ManifestTarget{
			ImportPath: "example.org/manifesttest/app",
			Srcs:       []string{appSrc},
			Module:     "@",
		},
		StdlibExportDir: stdlibDir,
		Deps: []ManifestDep{
			{
				ImportPath: "example.org/manifesttest/dep",
				ImportMap:  "example.org/manifesttest/dep",
				ExportFile: depExport,
				Srcs:       []string{depSrc},
				Module:     "@ext_dep",
			},
		},
		StrictDrops: true,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(tmp, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Poison GO_BORROW_GO_BIN so any accidental `go list` invocation fails loudly.
	t.Setenv("GO_BORROW_GO_BIN", filepath.Join(tmp, "nonexistent-go-binary"))

	lp, loadedManifest, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	if loadedManifest == nil || !loadedManifest.StrictDrops {
		t.Fatalf("expected loaded manifest with StrictDrops=true, got %+v", loadedManifest)
	}
	if lp == nil {
		t.Fatal("expected non-nil LoadedPackage")
	}
	if lp.ImportPath != "example.org/manifesttest/app" || lp.Name != "app" {
		t.Errorf("unexpected package identity: importPath=%q name=%q", lp.ImportPath, lp.Name)
	}
	if lp.ModulePath != "@" || !lp.ModuleMain {
		t.Errorf("expected main module '@', got ModulePath=%q ModuleMain=%v", lp.ModulePath, lp.ModuleMain)
	}
	if lp.Dir != "" {
		t.Errorf("expected empty Dir in manifest mode, got %q", lp.Dir)
	}
	if lp.Pkg == nil || lp.Info == nil || lp.Pkg.Scope().Lookup("Run") == nil {
		t.Fatalf("expected type-checked package with Run symbol")
	}
	if len(lp.Dependencies) != 1 {
		t.Fatalf("expected 1 dependency, got %d", len(lp.Dependencies))
	}
	di := lp.Dependencies[0]
	if di.ImportPath != "example.org/manifesttest/dep" || di.ModulePath != "@ext_dep" || di.ModuleMain {
		t.Errorf("unexpected dep info: %+v", di)
	}
	if len(di.Files) != 1 {
		t.Errorf("expected dep source containing //borrow: directive to be parsed into Files, got %d", len(di.Files))
	}
}

func TestLoadFromManifestEmptySrcs(t *testing.T) {
	lp, err := LoadFromManifest(&Manifest{
		Target: ManifestTarget{
			ImportPath: "example.org/empty",
			Srcs:       []string{"readme.txt"},
			Module:     "@",
		},
	})
	if err != nil {
		t.Fatalf("expected nil error for empty Go srcs, got %v", err)
	}
	if lp != nil {
		t.Fatalf("expected nil LoadedPackage for empty Go srcs, got %+v", lp)
	}
}
