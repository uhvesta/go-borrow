package schema

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseTOML(t *testing.T) {
	input := `
# Top-level comment
title = "hello\n\"world\"\t\u0041"
raw = 'C:\no\escapes'
enabled = true
disabled = false
count = 42
negative = -1_000
dotted.key = "nested"

[packages."encoding/json".functions.Unmarshal]
params = [
  "ref", # comment inside array
  "mut", # trailing comma allowed
]
returns = ["copy"]

[packages.os.methods.'(*File).Read']
receiver = "mut"
params = ["mut"]
returns = [{ mode = "copy" }, { mode = "copy" }]

[inline]
empty = {}
nested = { a = 1, b = { c = "ok" } }
arr = [
  { mode = "ref", borrows_from = "receiver", variadic = false },
]
`
	doc, err := parseTOML([]byte(input))
	if err != nil {
		t.Fatalf("parseTOML failed: %v", err)
	}

	if got := doc["title"]; got != "hello\n\"world\"\tA" {
		t.Errorf("title = %q, want %q", got, "hello\n\"world\"\tA")
	}
	if got := doc["raw"]; got != `C:\no\escapes` {
		t.Errorf("raw = %q, want %q", got, `C:\no\escapes`)
	}
	if got := doc["enabled"]; got != true {
		t.Errorf("enabled = %v, want true", got)
	}
	if got := doc["disabled"]; got != false {
		t.Errorf("disabled = %v, want false", got)
	}
	if got := doc["count"]; got != int64(42) {
		t.Errorf("count = %v (%T), want int64(42)", got, got)
	}
	if got := doc["negative"]; got != int64(-1000) {
		t.Errorf("negative = %v, want -1000", got)
	}

	dotted := doc["dotted"].(map[string]any)
	if dotted["key"] != "nested" {
		t.Errorf("dotted.key = %v, want nested", dotted["key"])
	}

	pkgs := doc["packages"].(map[string]any)
	jsonPkg := pkgs["encoding/json"].(map[string]any)
	unmarshal := jsonPkg["functions"].(map[string]any)["Unmarshal"].(map[string]any)
	if !reflect.DeepEqual(unmarshal["params"], []any{"ref", "mut"}) {
		t.Errorf("Unmarshal params = %#v", unmarshal["params"])
	}

	osPkg := pkgs["os"].(map[string]any)
	readMethod := osPkg["methods"].(map[string]any)["(*File).Read"].(map[string]any)
	if readMethod["receiver"] != "mut" {
		t.Errorf("(*File).Read receiver = %v, want mut", readMethod["receiver"])
	}

	inline := doc["inline"].(map[string]any)
	if len(inline["empty"].(map[string]any)) != 0 {
		t.Errorf("expected empty inline table, got %#v", inline["empty"])
	}
	nested := inline["nested"].(map[string]any)
	if nested["b"].(map[string]any)["c"] != "ok" {
		t.Errorf("unexpected nested inline table: %#v", nested)
	}
}

func TestParseTOMLCRLF(t *testing.T) {
	input := "version = \"1\"\r\n[packages.foo.types.Bar]\r\nmode = \"owned\"\r\n"
	doc, err := parseTOML([]byte(input))
	if err != nil {
		t.Fatalf("parseTOML CRLF failed: %v", err)
	}
	if doc["version"] != "1" {
		t.Errorf("version = %v, want 1", doc["version"])
	}
}

func TestParseTOMLErrors(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"unterminated string", `a = "hello`},
		{"newline in basic string", "a = \"hello\nworld\""},
		{"invalid escape", `a = "\q"`},
		{"unterminated literal string", `a = 'hello`},
		{"missing equals", `a "hello"`},
		{"duplicate key", "a = 1\na = 2\n"},
		{"duplicate table header", "[a]\nx = 1\n[a]\ny = 2\n"},
		{"unterminated table header", "[a.b\nx = 1\n"},
		{"unterminated array", "a = [1, 2"},
		{"missing comma in array", "a = [1 2]"},
		{"unterminated inline table", "a = { x = 1"},
		{"bad integer underscore", "a = 1__0"},
		{"trailing garbage", "a = 1 foo"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseTOML([]byte(tc.input)); err == nil {
				t.Errorf("expected error for %q, got nil", tc.input)
			}
		})
	}
}

func TestDefaultRegistryLoadsAndValidates(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry() failed: %v", err)
	}

	expectedPkgs := []string{
		"archive/tar",
		"archive/zip",
		"bufio",
		"bytes",
		"compress/gzip",
		"context",
		"crypto/tls",
		"database/sql",
		"encoding/csv",
		"encoding/json",
		"encoding/xml",
		"fmt",
		"hash",
		"io",
		"log/slog",
		"maps",
		"net",
		"net/http",
		"net/url",
		"os",
		"os/exec",
		"path/filepath",
		"regexp",
		"slices",
		"sort",
		"strconv",
		"strings",
		"sync",
		"sync/atomic",
		"time",
	}
	gotPkgs := reg.Packages()
	if !reflect.DeepEqual(gotPkgs, expectedPkgs) {
		t.Errorf("Packages() = %v, want %v", gotPkgs, expectedPkgs)
	}
	if len(gotPkgs) < 30 {
		t.Errorf("expected at least 30 stdlib packages, got %d", len(gotPkgs))
	}
}

func TestStdlibSpecs(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry() failed: %v", err)
	}

	// os.File must_drop + Close moves receiver
	fileSpec, ok := reg.LookupType("os", "File")
	if !ok {
		t.Fatal("expected os.File type spec")
	}
	if fileSpec.Mode != ModeOwned || !fileSpec.MustDrop || !reflect.DeepEqual(fileSpec.DropMethods, []string{"Close"}) {
		t.Errorf("unexpected os.File spec: %+v", fileSpec)
	}

	closeSpec, ok := reg.LookupMethod("os", "File", true, "Close")
	if !ok {
		t.Fatal("expected (*os.File).Close method spec")
	}
	if closeSpec.Receiver != ModeMove {
		t.Errorf("(*os.File).Close receiver = %q, want %q", closeSpec.Receiver, ModeMove)
	}

	// bytes.(*Buffer).Bytes borrows from receiver
	bufBytes, ok := reg.LookupMethod("bytes", "Buffer", true, "Bytes")
	if !ok {
		t.Fatal("expected (*bytes.Buffer).Bytes method spec")
	}
	if bufBytes.Receiver != ModeRef {
		t.Errorf("(*Buffer).Bytes receiver = %q, want %q", bufBytes.Receiver, ModeRef)
	}
	if len(bufBytes.Returns) != 1 || bufBytes.Returns[0].Mode != ModeRef || bufBytes.Returns[0].BorrowsFrom != "receiver" {
		t.Errorf("unexpected (*Buffer).Bytes returns: %+v", bufBytes.Returns)
	}

	// io.LimitReader mutably borrows from param:0 (P72)
	limitReader, ok := reg.LookupFunc("io", "LimitReader")
	if !ok {
		t.Fatal("expected io.LimitReader func spec")
	}
	if len(limitReader.Returns) != 1 || limitReader.Returns[0].Mode != ModeMut || limitReader.Returns[0].BorrowsFrom != "param:0" {
		t.Errorf("unexpected io.LimitReader returns: %+v", limitReader.Returns)
	}

	// fmt.Printf has copy format string + variadic ref args
	printfSpec, ok := reg.LookupFunc("fmt", "Printf")
	if !ok {
		t.Fatal("expected fmt.Printf func spec")
	}
	if len(printfSpec.Params) != 2 || printfSpec.Params[0].Mode != ModeCopy || printfSpec.Params[1].Mode != ModeRef || !printfSpec.Params[1].Variadic {
		t.Errorf("unexpected fmt.Printf params: %+v", printfSpec.Params)
	}

	// encoding/json.Unmarshal takes ref + mut
	unmarshalSpec, ok := reg.LookupFunc("encoding/json", "Unmarshal")
	if !ok {
		t.Fatal("expected encoding/json.Unmarshal func spec")
	}
	if len(unmarshalSpec.Params) != 2 || unmarshalSpec.Params[0].Mode != ModeRef || unmarshalSpec.Params[1].Mode != ModeMut {
		t.Errorf("unexpected encoding/json.Unmarshal params: %+v", unmarshalSpec.Params)
	}

	// bufio.(*Scanner).Bytes borrows from receiver
	scanBytes, ok := reg.LookupMethod("bufio", "Scanner", true, "Bytes")
	if !ok {
		t.Fatal("expected (*bufio.Scanner).Bytes method spec")
	}
	if len(scanBytes.Returns) != 1 || scanBytes.Returns[0].BorrowsFrom != "receiver" {
		t.Errorf("unexpected (*Scanner).Bytes returns: %+v", scanBytes.Returns)
	}

	// database/sql.Tx has two drop methods
	txSpec, ok := reg.LookupType("database/sql", "Tx")
	if !ok {
		t.Fatal("expected database/sql.Tx type spec")
	}
	if !txSpec.MustDrop || !reflect.DeepEqual(txSpec.DropMethods, []string{"Commit", "Rollback"}) {
		t.Errorf("unexpected database/sql.Tx spec: %+v", txSpec)
	}

	// time.Time is copy, time.Timer is owned must_drop
	timeSpec, ok := reg.LookupType("time", "Time")
	if !ok || timeSpec.Mode != ModeCopy {
		t.Errorf("expected time.Time to be copy, got %+v (ok=%v)", timeSpec, ok)
	}
	timerSpec, ok := reg.LookupType("time", "Timer")
	if !ok || timerSpec.Mode != ModeOwned || !timerSpec.MustDrop {
		t.Errorf("expected time.Timer to be owned must_drop, got %+v (ok=%v)", timerSpec, ok)
	}

	// context.Context and net/http.Client are shared
	ctxSpec, ok := reg.LookupType("context", "Context")
	if !ok || ctxSpec.Mode != ModeShared {
		t.Errorf("expected context.Context to be shared, got %+v (ok=%v)", ctxSpec, ok)
	}
	clientSpec, ok := reg.LookupType("net/http", "Client")
	if !ok || clientSpec.Mode != ModeShared {
		t.Errorf("expected net/http.Client to be shared, got %+v (ok=%v)", clientSpec, ok)
	}
}

func TestCustomThirdPartyTOML(t *testing.T) {
	reg := NewRegistry()
	err := reg.LoadBytes([]byte(`
version = "1"

[packages."github.com/acme/kv".types.Store]
mode = "owned"
must_drop = true
drop_methods = ["Close"]
doc = "Embedded key-value store handle."

[packages."github.com/acme/kv".functions.Open]
params = ["copy"]
returns = ["owned", "copy"]

[packages."github.com/acme/kv".methods."(*Store).Get"]
receiver = "ref"
params = [
  { mode = "ref", lifetime = "k", escapes = false },
]
returns = [
  { mode = "ref", borrows_from = "receiver" },
  "copy",
]

[packages."github.com/acme/kv".methods."(*Store).Close"]
receiver = "move"
returns = ["copy"]
`))
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}

	storeType, ok := reg.LookupType("github.com/acme/kv", "Store")
	if !ok || storeType.Mode != ModeOwned || !storeType.MustDrop || storeType.Doc == "" {
		t.Errorf("unexpected Store type: %+v (ok=%v)", storeType, ok)
	}

	getSpec, ok := reg.LookupMethod("github.com/acme/kv", "Store", true, "Get")
	if !ok {
		t.Fatal("expected (*Store).Get")
	}
	wantParams := []ParamSpec{{Mode: ModeRef, Lifetime: "k", Escapes: false}}
	wantReturns := []ReturnSpec{{Mode: ModeRef, BorrowsFrom: "receiver"}, {Mode: ModeCopy}}
	if !reflect.DeepEqual(getSpec.Params, wantParams) {
		t.Errorf("Get params = %+v, want %+v", getSpec.Params, wantParams)
	}
	if !reflect.DeepEqual(getSpec.Returns, wantReturns) {
		t.Errorf("Get returns = %+v, want %+v", getSpec.Returns, wantReturns)
	}
}

func TestLookupMethodFallback(t *testing.T) {
	reg := NewRegistry()
	err := reg.LoadBytes([]byte(`
version = "1"

[packages."example.com/pkg".methods."(*Conn).Write"]
receiver = "mut"
params = ["ref"]

[packages."example.com/pkg".methods."(Point).Norm"]
receiver = "ref"
returns = ["copy"]

[packages."example.com/pkg".methods."(*Dual).Do"]
receiver = "mut"
`))
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}

	if ms, ok := reg.LookupMethod("example.com/pkg", "Conn", true, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("exact ptr lookup failed: %+v, ok=%v", ms, ok)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Conn", false, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("value->ptr fallback failed: %+v, ok=%v", ms, ok)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Point", false, "Norm"); !ok || ms.Receiver != ModeRef {
		t.Errorf("exact value lookup failed: %+v, ok=%v", ms, ok)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Point", true, "Norm"); !ok || ms.Receiver != ModeRef {
		t.Errorf("ptr->value fallback failed: %+v, ok=%v", ms, ok)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "*Conn", false, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("leading * lookup failed: %+v, ok=%v", ms, ok)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", true, "Do"); !ok || ms.Receiver != ModeMut {
		t.Errorf("expected (*Dual).Do for isPtr=true, got %+v", ms)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", false, "Do"); !ok || ms.Receiver != ModeMut {
		t.Errorf("expected (*Dual).Do for isPtr=false, got %+v", ms)
	}

	// Same-file conflicting receiver spellings for the same Go method must be rejected.
	if dupErr := NewRegistry().LoadBytes([]byte(`
version = "1"

[packages."example.com/pkg".methods."(*Dual).Do"]
receiver = "mut"

[packages."example.com/pkg".methods."(Dual).Do"]
receiver = "ref"
`)); dupErr == nil {
		t.Errorf("expected error when single schema defines both (*Dual).Do and (Dual).Do")
	}

	// A later unlocked load using alternate receiver spelling replaces the canonical entry for both lookups.
	if err := reg.LoadBytes([]byte(`
version = "1"

[packages."example.com/pkg".methods."(Dual).Do"]
receiver = "ref"
`)); err != nil {
		t.Fatalf("LoadBytes override failed: %v", err)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", true, "Do"); !ok || ms.Receiver != ModeRef {
		t.Errorf("expected canonical override (Dual).Do for isPtr=true, got %+v", ms)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", false, "Do"); !ok || ms.Receiver != ModeRef {
		t.Errorf("expected canonical override (Dual).Do for isPtr=false, got %+v", ms)
	}
	if _, ok := reg.LookupMethod("example.com/pkg", "Conn", true, "Missing"); ok {
		t.Error("expected missing method lookup to return false")
	}
	if _, ok := reg.LookupMethod("unknown/pkg", "Conn", true, "Write"); ok {
		t.Error("expected unknown package lookup to return false")
	}
}

func TestOverrideAndDefensiveCopy(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry() failed: %v", err)
	}

	override := `
version = "1"

[packages.os.types.File]
mode = "owned"
must_drop = false

[packages."github.com/custom/lib".functions.Consume]
params = ["move"]
returns = ["copy"]
`
	if err := reg.LoadBytes([]byte(override)); err != nil {
		t.Fatalf("LoadBytes override failed: %v", err)
	}

	fileSpec, ok := reg.LookupType("os", "File")
	if !ok {
		t.Fatal("expected os.File after override")
	}
	if fileSpec.MustDrop {
		t.Error("expected os.File must_drop to be overridden to false")
	}

	if _, ok := reg.LookupFunc("os", "Open"); !ok {
		t.Error("expected os.Open to remain registered after partial package override")
	}

	consumeSpec, ok := reg.LookupFunc("github.com/custom/lib", "Consume")
	if !ok || len(consumeSpec.Params) != 1 || consumeSpec.Params[0].Mode != ModeMove {
		t.Errorf("unexpected custom Consume spec: %+v (ok=%v)", consumeSpec, ok)
	}

	// Mutating returned slice must not affect Registry
	consumeSpec.Params[0].Mode = ModeCopy
	again, _ := reg.LookupFunc("github.com/custom/lib", "Consume")
	if again.Params[0].Mode != ModeMove {
		t.Error("mutating returned FuncSpec corrupted Registry")
	}
}

func TestLoadFileAndLoadDir(t *testing.T) {
	dir := t.TempDir()

	file1 := filepath.Join(dir, "01-base.borrow.toml")
	file2 := filepath.Join(dir, "02-override.borrow.toml")
	ignored := filepath.Join(dir, "notes.toml")

	if err := os.WriteFile(file1, []byte(`
version = "1"

[packages."example.com/a".types.Handle]
mode = "owned"
must_drop = true
drop_methods = ["Close"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file2, []byte(`
version = "1"

[packages."example.com/a".types.Handle]
mode = "shared"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(ignored, []byte(`not valid toml ===`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	if err := reg.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir failed: %v", err)
	}

	ts, ok := reg.LookupType("example.com/a", "Handle")
	if !ok || ts.Mode != ModeShared {
		t.Errorf("expected 02-override to win, got %+v (ok=%v)", ts, ok)
	}

	if err := reg.LoadFile(filepath.Join(dir, "does-not-exist.borrow.toml")); err == nil {
		t.Error("expected error loading nonexistent file")
	}
}

func TestDecodeErrors(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name:    "unknown top-level key",
			toml:    "version = \"1\"\nextra = true\n",
			wantErr: "unknown top-level key",
		},
		{
			name:    "unknown type field",
			toml:    "version = \"1\"\n[packages.p.types.T]\nmode = \"owned\"\nfoo = 1\n",
			wantErr: "unknown field",
		},
		{
			name:    "wrong param type",
			toml:    "version = \"1\"\n[packages.p.functions.F]\nparams = [123]\n",
			wantErr: "must be a mode string or inline table",
		},
		{
			name:    "wrong return type",
			toml:    "version = \"1\"\n[packages.p.functions.F]\nreturns = [true]\n",
			wantErr: "must be a mode string or inline table",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			err := reg.LoadBytes([]byte(tc.toml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name    string
		file    *File
		wantErr string
	}{
		{
			name:    "nil file",
			file:    nil,
			wantErr: "nil",
		},
		{
			name:    "bad version",
			file:    &File{Version: "2"},
			wantErr: "unsupported schema version",
		},
		{
			name: "invalid type mode",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Types: map[string]TypeSpec{"T": {Mode: "bogus"}}},
				},
			},
			wantErr: "invalid mode",
		},
		{
			name: "empty drop method",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Types: map[string]TypeSpec{"T": {Mode: ModeOwned, MustDrop: true, DropMethods: []string{""}}}},
				},
			},
			wantErr: "drop_methods",
		},
		{
			name: "function with receiver",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {Receiver: ModeRef}}},
				},
			},
			wantErr: "must not specify a receiver",
		},
		{
			name: "invalid method receiver mode",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Methods: map[string]FuncSpec{"(*T).M": {Receiver: "invalid"}}},
				},
			},
			wantErr: "invalid receiver mode",
		},
		{
			name: "invalid param mode",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {Params: []ParamSpec{{Mode: "nope"}}}}},
				},
			},
			wantErr: "invalid mode",
		},
		{
			name: "non-last variadic param",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {Params: []ParamSpec{
						{Mode: ModeRef, Variadic: true},
						{Mode: ModeCopy},
					}}}},
				},
			},
			wantErr: "variadic",
		},
		{
			name: "borrows_from receiver on function",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {
						Returns: []ReturnSpec{{Mode: ModeRef, BorrowsFrom: "receiver"}},
					}}},
				},
			},
			wantErr: "only valid on methods",
		},
		{
			name: "borrows_from out of range",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {
						Params:  []ParamSpec{{Mode: ModeRef}},
						Returns: []ReturnSpec{{Mode: ModeRef, BorrowsFrom: "param:1"}},
					}}},
				},
			},
			wantErr: "out of range",
		},
		{
			name: "borrows_from negative",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {
						Params:  []ParamSpec{{Mode: ModeRef}},
						Returns: []ReturnSpec{{Mode: ModeRef, BorrowsFrom: "param:-1"}},
					}}},
				},
			},
			wantErr: "non-negative integer",
		},
		{
			name: "borrows_from invalid syntax",
			file: &File{
				Version: "1",
				Packages: map[string]PackageSpec{
					"pkg": {Functions: map[string]FuncSpec{"F": {
						Returns: []ReturnSpec{{Mode: ModeRef, BorrowsFrom: "global"}},
					}}},
				},
			},
			wantErr: "invalid borrows_from",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.file)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestParseYAML(t *testing.T) {
	input := `
# Full-line comment
version: "1" # inline comment
packages:
  "encoding/json":
    functions:
      Unmarshal:
        params: [ref, mut]
        returns: [copy]
  os:
    types:
      File:
        mode: owned
        must_drop: true
        drop_methods: [Close]
        doc: "Open file \"handle\"\nwith newline"
    methods:
      "(*File).Read":
        receiver: mut
        params:
          - mut
        returns:
          - copy
          - copy
      '(*File).Slice':
        receiver: ref
        params:
          - mode: ref
            lifetime: a
            escapes: false
        returns:
          - mode: ref
            borrows_from: receiver
          - {mode: mut, borrows_from: param:0}
`
	doc, err := parseYAML([]byte(input))
	if err != nil {
		t.Fatalf("parseYAML failed: %v", err)
	}
	if doc["version"] != "1" {
		t.Errorf("version = %v, want 1", doc["version"])
	}
	pkgs := doc["packages"].(map[string]any)
	jsonPkg := pkgs["encoding/json"].(map[string]any)
	unmarshal := jsonPkg["functions"].(map[string]any)["Unmarshal"].(map[string]any)
	if !reflect.DeepEqual(unmarshal["params"], []any{"ref", "mut"}) {
		t.Errorf("Unmarshal params = %#v", unmarshal["params"])
	}
	osPkg := pkgs["os"].(map[string]any)
	fileType := osPkg["types"].(map[string]any)["File"].(map[string]any)
	if fileType["must_drop"] != true {
		t.Errorf("File.must_drop = %v, want true", fileType["must_drop"])
	}
	if fileType["doc"] != "Open file \"handle\"\nwith newline" {
		t.Errorf("File.doc = %q", fileType["doc"])
	}
	sliceMethod := osPkg["methods"].(map[string]any)["(*File).Slice"].(map[string]any)
	rets := sliceMethod["returns"].([]any)
	if len(rets) != 2 {
		t.Fatalf("expected 2 returns, got %d", len(rets))
	}
	r0 := rets[0].(map[string]any)
	r1 := rets[1].(map[string]any)
	if r0["borrows_from"] != "receiver" || r1["borrows_from"] != "param:0" {
		t.Errorf("unexpected returns: %#v, %#v", r0, r1)
	}
}

func TestParseYAMLErrors(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"tabs for indent", "a:\n\tb: 1\n"},
		{"duplicate key", "a: 1\na: 2\n"},
		{"unterminated double quote", "a: \"hello\n"},
		{"unterminated single quote", "a: 'hello\n"},
		{"unterminated flow seq", "a: [1, 2\n"},
		{"unterminated flow map", "a: {x: 1\n"},
		{"bad indent", "a:\n  b: 1\n c: 2\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseYAML([]byte(tc.input)); err == nil {
				t.Errorf("expected error for %q, got nil", tc.input)
			}
		})
	}
}

func TestLoadYAMLAndAutoDetect(t *testing.T) {
	yamlDoc := `
version: 1
packages:
  "github.com/acme/cache":
    types:
      Cache:
        mode: owned
        must_drop: true
        drop_methods: [Close]
    methods:
      "(*Cache).Get":
        receiver: ref
        params: [ref]
        returns:
          - mode: ref
            borrows_from: receiver
          - copy
      "(*Cache).Close":
        receiver: move
        returns: [copy]
`
	// Explicit LoadYAMLBytes
	reg1 := NewRegistry()
	if err := reg1.LoadYAMLBytes([]byte(yamlDoc)); err != nil {
		t.Fatalf("LoadYAMLBytes failed: %v", err)
	}
	if ts, ok := reg1.LookupType("github.com/acme/cache", "Cache"); !ok || !ts.MustDrop {
		t.Errorf("unexpected Cache type: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg1.LookupMethod("github.com/acme/cache", "Cache", true, "Get"); !ok || len(ms.Returns) != 2 || ms.Returns[0].BorrowsFrom != "receiver" {
		t.Errorf("unexpected (*Cache).Get: %+v (ok=%v)", ms, ok)
	}

	// Auto-detecting LoadBytes handles YAML
	reg2 := NewRegistry()
	if err := reg2.LoadBytes([]byte(yamlDoc)); err != nil {
		t.Fatalf("LoadBytes(YAML) failed: %v", err)
	}
	if _, ok := reg2.LookupType("github.com/acme/cache", "Cache"); !ok {
		t.Error("expected Cache type via LoadBytes auto-detect")
	}

	// Auto-detecting LoadBytes handles TOML
	tomlDoc := "version = \"1\"\n[packages.\"github.com/acme/t\".types.Item]\nmode = \"copy\"\n"
	if err := reg2.LoadBytes([]byte(tomlDoc)); err != nil {
		t.Fatalf("LoadBytes(TOML) failed: %v", err)
	}
	if ts, ok := reg2.LookupType("github.com/acme/t", "Item"); !ok || ts.Mode != ModeCopy {
		t.Errorf("unexpected Item type: %+v (ok=%v)", ts, ok)
	}
}

func TestMixedTOMLAndYAMLLayering(t *testing.T) {
	authorDir := t.TempDir()
	consumerDir := t.TempDir()

	// Library author ships borrow.toml inside their package directory.
	if err := os.WriteFile(filepath.Join(authorDir, "borrow.toml"), []byte(`
version = "1"

[packages."github.com/acme/db".types.Conn]
mode = "owned"
must_drop = true
drop_methods = ["Close"]

[packages."github.com/acme/db".methods."(*Conn).Query"]
receiver = "mut"
params = ["copy"]
returns = ["owned", "copy"]

[packages."github.com/acme/db".methods."(*Conn).Close"]
receiver = "move"
returns = ["copy"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Consumer overrides (*Conn).Query in .borrow.yaml and adds a helper in .borrow.yml.
	if err := os.WriteFile(filepath.Join(consumerDir, "override.borrow.yaml"), []byte(`
version: "1"
packages:
  "github.com/acme/db":
    methods:
      "(*Conn).Query":
        receiver: ref
        params: [copy]
        returns: [owned, copy]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumerDir, "extra.borrow.yml"), []byte(`
version: "1"
packages:
  "github.com/acme/db":
    functions:
      Ping:
        params: [ref]
        returns: [copy]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry() failed: %v", err)
	}
	if err := reg.DiscoverDir(authorDir); err != nil {
		t.Fatalf("DiscoverDir(authorDir) failed: %v", err)
	}
	if err := reg.DiscoverDir(consumerDir); err != nil {
		t.Fatalf("DiscoverDir(consumerDir) failed: %v", err)
	}

	// Author's Conn type and Close method remain intact.
	if ts, ok := reg.LookupType("github.com/acme/db", "Conn"); !ok || !ts.MustDrop {
		t.Errorf("expected author's Conn type, got %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("github.com/acme/db", "Conn", true, "Close"); !ok || ms.Receiver != ModeMove {
		t.Errorf("expected author's Close method, got %+v (ok=%v)", ms, ok)
	}

	// Consumer's YAML override wins for (*Conn).Query.
	if ms, ok := reg.LookupMethod("github.com/acme/db", "Conn", true, "Query"); !ok || ms.Receiver != ModeRef {
		t.Errorf("expected consumer override receiver=ref for Query, got %+v (ok=%v)", ms, ok)
	}

	// Consumer's .yml addition is loaded.
	if fs, ok := reg.LookupFunc("github.com/acme/db", "Ping"); !ok || len(fs.Params) != 1 || fs.Params[0].Mode != ModeRef {
		t.Errorf("expected consumer Ping func, got %+v (ok=%v)", fs, ok)
	}
}

func TestDiscoverDir(t *testing.T) {
	reg := NewRegistry()

	// Non-existent directory is silently ignored.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if err := reg.DiscoverDir(missing); err != nil {
		t.Fatalf("DiscoverDir on missing dir returned error: %v", err)
	}

	// Existing directory with borrow.yaml + non-schema files.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "borrow.yaml"), []byte(`
version: "1"
packages:
  "example.com/lib":
    types:
      Token:
        mode: copy
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# not a schema"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := reg.DiscoverDir(dir); err != nil {
		t.Fatalf("DiscoverDir failed: %v", err)
	}
	if ts, ok := reg.LookupType("example.com/lib", "Token"); !ok || ts.Mode != ModeCopy {
		t.Errorf("expected Token from borrow.yaml, got %+v (ok=%v)", ts, ok)
	}
}

func TestSplitLibraryIncludesAndGlobs(t *testing.T) {
	root := t.TempDir()
	partsDir := filepath.Join(root, "parts")
	if err := os.MkdirAll(partsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Split a single library ("example.com/db") across multiple TOML and YAML files.
	if err := os.WriteFile(filepath.Join(partsDir, "01_types.borrow.toml"), []byte(`
version = "1"

[packages."example.com/db".types.Conn]
mode = "owned"
must_drop = true
drop_methods = ["Close"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(partsDir, "02_methods.borrow.yaml"), []byte(`
version: "1"
packages:
  "example.com/db":
    methods:
      "(*Conn).Query":
        receiver: ref
        params: [copy]
        returns: [owned, copy]
      "(*Conn).Close":
        receiver: move
        returns: [copy]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Root index file composes parts via glob and overrides one method.
	indexPath := filepath.Join(root, "borrow.toml")
	if err := os.WriteFile(indexPath, []byte(`
version = "1"
includes = ["parts/*.borrow.*"]

[packages."example.com/db".methods."(*Conn).Query"]
receiver = "mut"
params = ["copy"]
returns = ["owned", "copy"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	if err := reg.LoadFile(indexPath); err != nil {
		t.Fatalf("LoadFile with includes failed: %v", err)
	}

	if ts, ok := reg.LookupType("example.com/db", "Conn"); !ok || !ts.MustDrop {
		t.Errorf("expected Conn from 01_types.borrow.toml, got %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("example.com/db", "Conn", true, "Close"); !ok || ms.Receiver != ModeMove {
		t.Errorf("expected (*Conn).Close from 02_methods.borrow.yaml, got %+v (ok=%v)", ms, ok)
	}
	// Parent file overrides included (*Conn).Query receiver from ref -> mut.
	if ms, ok := reg.LookupMethod("example.com/db", "Conn", true, "Query"); !ok || ms.Receiver != ModeMut {
		t.Errorf("expected parent override (*Conn).Query receiver=mut, got %+v (ok=%v)", ms, ok)
	}

	// Verify include cycle detection.
	cycA := filepath.Join(root, "a.borrow.toml")
	cycB := filepath.Join(root, "b.borrow.toml")
	_ = os.WriteFile(cycA, []byte("version = \"1\"\nincludes = [\"b.borrow.toml\"]\n"), 0o600)
	_ = os.WriteFile(cycB, []byte("version = \"1\"\nincludes = [\"a.borrow.toml\"]\n"), 0o600)
	if err := NewRegistry().LoadFile(cycA); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("expected include cycle error, got %v", err)
	}
}

func TestLoadDirRecursive(t *testing.T) {
	root := t.TempDir()
	subA := filepath.Join(root, "thirdparty", "db")
	subB := filepath.Join(root, "thirdparty", "cache")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subB, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(subA, "conn.borrow.toml"), []byte(`
version = "1"
[packages."example.com/db".types.Conn]
mode = "owned"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subA, "tx.borrow.yaml"), []byte(`
version: "1"
packages:
  "example.com/db":
    types:
      Tx:
        mode: owned
        must_drop: true
        drop_methods: [Commit, Rollback]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subB, "cache.borrow.toml"), []byte(`
version = "1"
[packages."example.com/cache".types.Client]
mode = "shared"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	if err := reg.DiscoverDirRecursive(filepath.Join(root, "does-not-exist")); err != nil {
		t.Fatalf("DiscoverDirRecursive on missing dir failed: %v", err)
	}
	if err := reg.LoadDirRecursive(root); err != nil {
		t.Fatalf("LoadDirRecursive failed: %v", err)
	}

	if ts, ok := reg.LookupType("example.com/db", "Conn"); !ok || ts.Mode != ModeOwned {
		t.Errorf("expected db.Conn, got %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("example.com/db", "Tx"); !ok || !ts.MustDrop {
		t.Errorf("expected db.Tx, got %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("example.com/cache", "Client"); !ok || ts.Mode != ModeShared {
		t.Errorf("expected cache.Client, got %+v (ok=%v)", ts, ok)
	}
}

func TestPathPoliciesTOMLAndYAML(t *testing.T) {
	reg := NewRegistry()

	// TOML [[policies]] with broad strict rule + audited disabled carve-out.
	if err := reg.LoadTOMLBytes([]byte(`
version = "1"

[[policies]]
paths = ["github.com/acme/app/**"]
mode = "strict"
forbid_reflect = true
doc = "Enforce strict ownership across the app."

[[policies]]
paths = ["github.com/acme/app/internal/arena/**"]
mode = "disabled"
doc = "Audited low-level arena boundary."
`)); err != nil {
		t.Fatalf("LoadTOMLBytes policies failed: %v", err)
	}

	// YAML override relaxing forbid_raw_pointers on one legacy subpackage.
	if err := reg.LoadYAMLBytes([]byte(`
version: "1"
policies:
  - paths: ["github.com/acme/app/legacy/*"]
    mode: strict
    forbid_raw_pointers: false
    forbid_unannotated_imports: false
`)); err != nil {
		t.Fatalf("LoadYAMLBytes policies failed: %v", err)
	}

	// Core package: strict defaults + forbid_reflect = true.
	corePol := reg.ResolvePolicy("github.com/acme/app/core/payments", false)
	if corePol.Mode != PolicyStrict || !corePol.StrictDrops || !corePol.ForbidUnsafe || !corePol.ForbidReflect || !corePol.ForbidRawPointers || !corePol.ForbidUnannotatedImports {
		t.Fatalf("unexpected core policy: %+v", corePol)
	}

	// Audited arena package: disabled.
	arenaPol := reg.ResolvePolicy("github.com/acme/app/internal/arena", true)
	if arenaPol.Mode != PolicyDisabled || arenaPol.ForbidUnsafe || arenaPol.StrictDrops {
		t.Fatalf("expected disabled policy for arena, got %+v", arenaPol)
	}

	// Legacy subpackage: YAML override disables raw pointer & unannotated import checks while keeping strict drops & forbid_unsafe.
	legacyPol := reg.ResolvePolicy("github.com/acme/app/legacy/v1", false)
	if legacyPol.Mode != PolicyStrict || !legacyPol.StrictDrops || !legacyPol.ForbidUnsafe || legacyPol.ForbidRawPointers || legacyPol.ForbidUnannotatedImports {
		t.Fatalf("unexpected legacy policy: %+v", legacyPol)
	}

	// Unmatched external package: falls back to standard with defaultStrictDrops.
	otherPol := reg.ResolvePolicy("example.com/other/pkg", true)
	if otherPol.Mode != PolicyStandard || !otherPol.StrictDrops || otherPol.ForbidUnsafe {
		t.Fatalf("unexpected unmatched policy: %+v", otherPol)
	}

	// Validation errors.
	if err := NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n[[policies]]\nmode = \"strict\"\n")); err == nil {
		t.Error("expected error for policy with empty paths")
	}
	if err := NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n[[policies]]\npaths = [\"**\"]\nmode = \"bogus\"\n")); err == nil {
		t.Error("expected error for invalid policy mode")
	}
}




func TestExpandedStdlibSpecs(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry() failed: %v", err)
	}

	// io interface types and methods
	for _, typeName := range []string{"Closer", "ReadCloser", "WriteCloser", "ReadWriteCloser"} {
		ts, ok := reg.LookupType("io", typeName)
		if !ok || ts.Mode != ModeOwned || !ts.MustDrop || !reflect.DeepEqual(ts.DropMethods, []string{"Close"}) {
			t.Errorf("unexpected io.%s spec: %+v (ok=%v)", typeName, ts, ok)
		}
		ms, ok := reg.LookupMethod("io", typeName, false, "Close")
		if !ok || ms.Receiver != ModeMove {
			t.Errorf("unexpected (io.%s).Close spec: %+v (ok=%v)", typeName, ms, ok)
		}
	}
	if ms, ok := reg.LookupMethod("io", "Reader", false, "Read"); !ok || ms.Receiver != ModeMut {
		t.Errorf("unexpected (io.Reader).Read spec: %+v (ok=%v)", ms, ok)
	}
	if ms, ok := reg.LookupMethod("io", "Writer", false, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("unexpected (io.Writer).Write spec: %+v (ok=%v)", ms, ok)
	}

	// net/http expansions
	if ts, ok := reg.LookupType("net/http", "Server"); !ok || ts.Mode != ModeShared {
		t.Errorf("unexpected net/http.Server: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("net/http", "ServeMux"); !ok || ts.Mode != ModeShared {
		t.Errorf("unexpected net/http.ServeMux: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("net/http", "Header"); !ok || ts.Mode != ModeOwned {
		t.Errorf("unexpected net/http.Header: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("net/http", "Request", true, "Clone"); !ok || ms.Receiver != ModeRef || len(ms.Params) != 1 || ms.Params[0].Mode != ModeShared {
		t.Errorf("unexpected (*http.Request).Clone: %+v (ok=%v)", ms, ok)
	}
	if ms, ok := reg.LookupMethod("net/http", "Response", true, "Write"); !ok || ms.Receiver != ModeRef || len(ms.Params) != 1 || ms.Params[0].Mode != ModeMut {
		t.Errorf("unexpected (*http.Response).Write: %+v (ok=%v)", ms, ok)
	}

	// net
	if ts, ok := reg.LookupType("net", "Conn"); !ok || ts.Mode != ModeOwned || !ts.MustDrop || !reflect.DeepEqual(ts.DropMethods, []string{"Close"}) {
		t.Errorf("unexpected net.Conn: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("net", "Listener"); !ok || !ts.MustDrop {
		t.Errorf("unexpected net.Listener: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("net", "PacketConn"); !ok || !ts.MustDrop {
		t.Errorf("unexpected net.PacketConn: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("net", "Dialer"); !ok || ts.Mode != ModeShared {
		t.Errorf("unexpected net.Dialer: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("net", "Conn", false, "Close"); !ok || ms.Receiver != ModeMove {
		t.Errorf("unexpected (net.Conn).Close: %+v (ok=%v)", ms, ok)
	}
	if fs, ok := reg.LookupFunc("net", "Dial"); !ok || len(fs.Returns) != 2 || fs.Returns[0].Mode != ModeOwned {
		t.Errorf("unexpected net.Dial: %+v (ok=%v)", fs, ok)
	}

	// os/exec
	if ts, ok := reg.LookupType("os/exec", "Cmd"); !ok || ts.Mode != ModeOwned {
		t.Errorf("unexpected os/exec.Cmd: %+v (ok=%v)", ts, ok)
	}
	if fs, ok := reg.LookupFunc("os/exec", "CommandContext"); !ok || len(fs.Params) != 3 || fs.Params[0].Mode != ModeShared || !fs.Params[2].Variadic {
		t.Errorf("unexpected os/exec.CommandContext: %+v (ok=%v)", fs, ok)
	}
	if ms, ok := reg.LookupMethod("os/exec", "Cmd", true, "CombinedOutput"); !ok || ms.Receiver != ModeMut {
		t.Errorf("unexpected (*exec.Cmd).CombinedOutput: %+v (ok=%v)", ms, ok)
	}

	// regexp
	if ts, ok := reg.LookupType("regexp", "Regexp"); !ok || ts.Mode != ModeShared {
		t.Errorf("unexpected regexp.Regexp: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("regexp", "Regexp", true, "Find"); !ok || len(ms.Returns) != 1 || ms.Returns[0].Mode != ModeRef || ms.Returns[0].BorrowsFrom != "param:0" {
		t.Errorf("unexpected (*regexp.Regexp).Find: %+v (ok=%v)", ms, ok)
	}
	if ms, ok := reg.LookupMethod("regexp", "Regexp", true, "ReplaceAll"); !ok || len(ms.Returns) != 1 || ms.Returns[0].Mode != ModeOwned {
		t.Errorf("unexpected (*regexp.Regexp).ReplaceAll: %+v (ok=%v)", ms, ok)
	}

	// archive/zip, archive/tar, compress/gzip, crypto/tls
	if ts, ok := reg.LookupType("archive/zip", "Writer"); !ok || !ts.MustDrop {
		t.Errorf("unexpected archive/zip.Writer: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("archive/tar", "Writer"); !ok || !ts.MustDrop {
		t.Errorf("unexpected archive/tar.Writer: %+v (ok=%v)", ts, ok)
	}
	if ts, ok := reg.LookupType("compress/gzip", "Writer"); !ok || !ts.MustDrop {
		t.Errorf("unexpected compress/gzip.Writer: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("compress/gzip", "Writer", true, "Close"); !ok || ms.Receiver != ModeMove {
		t.Errorf("unexpected (*gzip.Writer).Close: %+v (ok=%v)", ms, ok)
	}
	if ts, ok := reg.LookupType("crypto/tls", "Conn"); !ok || !ts.MustDrop {
		t.Errorf("unexpected crypto/tls.Conn: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("crypto/tls", "Conn", true, "Handshake"); !ok || ms.Receiver != ModeMut {
		t.Errorf("unexpected (*tls.Conn).Handshake: %+v (ok=%v)", ms, ok)
	}

	// encoding/csv, encoding/xml, hash
	if ms, ok := reg.LookupMethod("encoding/csv", "Writer", true, "Flush"); !ok || ms.Receiver != ModeMut {
		t.Errorf("unexpected (*csv.Writer).Flush: %+v (ok=%v)", ms, ok)
	}
	if fs, ok := reg.LookupFunc("encoding/xml", "Unmarshal"); !ok || len(fs.Params) != 2 || fs.Params[0].Mode != ModeRef || fs.Params[1].Mode != ModeMut {
		t.Errorf("unexpected encoding/xml.Unmarshal: %+v (ok=%v)", fs, ok)
	}
	if ms, ok := reg.LookupMethod("hash", "Hash", false, "Sum"); !ok || ms.Receiver != ModeRef {
		t.Errorf("unexpected (hash.Hash).Sum: %+v (ok=%v)", ms, ok)
	}

	// log/slog
	if ts, ok := reg.LookupType("log/slog", "Logger"); !ok || ts.Mode != ModeShared {
		t.Errorf("unexpected log/slog.Logger: %+v (ok=%v)", ts, ok)
	}
	if ms, ok := reg.LookupMethod("log/slog", "Logger", true, "With"); !ok || ms.Receiver != ModeRef || len(ms.Returns) != 1 || ms.Returns[0].Mode != ModeShared {
		t.Errorf("unexpected (*slog.Logger).With: %+v (ok=%v)", ms, ok)
	}

	// sync/atomic
	for _, typeName := range []string{"Bool", "Int32", "Int64", "Uint32", "Uint64", "Value", "Pointer"} {
		if ts, ok := reg.LookupType("sync/atomic", typeName); !ok || ts.Mode != ModeShared {
			t.Errorf("expected sync/atomic.%s to be shared, got %+v (ok=%v)", typeName, ts, ok)
		}
	}

	// net/url, path/filepath, sort, strconv
	if fs, ok := reg.LookupFunc("net/url", "Parse"); !ok || len(fs.Returns) != 2 || fs.Returns[0].Mode != ModeOwned {
		t.Errorf("unexpected net/url.Parse: %+v (ok=%v)", fs, ok)
	}
	if fs, ok := reg.LookupFunc("path/filepath", "Join"); !ok || len(fs.Params) != 1 || !fs.Params[0].Variadic {
		t.Errorf("unexpected path/filepath.Join: %+v (ok=%v)", fs, ok)
	}
	if fs, ok := reg.LookupFunc("sort", "Slice"); !ok || len(fs.Params) != 2 || fs.Params[0].Mode != ModeMut || fs.Params[1].Mode != ModeRef {
		t.Errorf("unexpected sort.Slice: %+v (ok=%v)", fs, ok)
	}
	if fs, ok := reg.LookupFunc("strconv", "AppendInt"); !ok || len(fs.Params) != 3 || fs.Params[0].Mode != ModeMut {
		t.Errorf("unexpected strconv.AppendInt: %+v (ok=%v)", fs, ok)
	}
}

func TestParseTOMLMultiLineStrings(t *testing.T) {
	input := `
basic = """
Line one
Line "two" and ""three""
Tab:\tEnd"""

trimmed = """
The quick brown \
  fox jumps over \
    the lazy dog."""

quoted_end = """Here are two quotes: """""

literal = '''
C:\raw\path\nno escapes
'single' and ''double'' quotes'''

lit_quoted_end = '''Ends with quote ''''
`
	doc, err := parseTOML([]byte(input))
	if err != nil {
		t.Fatalf("parseTOML multi-line strings failed: %v", err)
	}

	wantBasic := "Line one\nLine \"two\" and \"\"three\"\"\nTab:\tEnd"
	if got := doc["basic"]; got != wantBasic {
		t.Errorf("basic = %q, want %q", got, wantBasic)
	}

	wantTrimmed := "The quick brown fox jumps over the lazy dog."
	if got := doc["trimmed"]; got != wantTrimmed {
		t.Errorf("trimmed = %q, want %q", got, wantTrimmed)
	}

	wantQuotedEnd := `Here are two quotes: ""`
	if got := doc["quoted_end"]; got != wantQuotedEnd {
		t.Errorf("quoted_end = %q, want %q", got, wantQuotedEnd)
	}

	wantLiteral := "C:\\raw\\path\\nno escapes\n'single' and ''double'' quotes"
	if got := doc["literal"]; got != wantLiteral {
		t.Errorf("literal = %q, want %q", got, wantLiteral)
	}

	wantLitEnd := "Ends with quote '"
	if got := doc["lit_quoted_end"]; got != wantLitEnd {
		t.Errorf("lit_quoted_end = %q, want %q", got, wantLitEnd)
	}

	// Verify multi-line doc strings work inside a real schema document.
	reg := NewRegistry()
	err = reg.LoadTOMLBytes([]byte(`
version = "1"

[packages."example.com/ml".types.Handle]
mode = "owned"
doc = """
Multi-line documentation
for Handle."""
`))
	if err != nil {
		t.Fatalf("LoadTOMLBytes with multi-line doc failed: %v", err)
	}
	if ts, ok := reg.LookupType("example.com/ml", "Handle"); !ok || ts.Doc != "Multi-line documentation\nfor Handle." {
		t.Errorf("unexpected Handle doc: %+v (ok=%v)", ts, ok)
	}
}

func TestParseTOMLArrayOfTables(t *testing.T) {
	input := `
[[items]]
name = "first"
count = 1
[items.meta]
tag = "a"

[[items]]
name = "second"
count = 2
[items.meta]
tag = "b"

[[items.sub]]
k = "x"

[[items.sub]]
k = "y"
`
	doc, err := parseTOML([]byte(input))
	if err != nil {
		t.Fatalf("parseTOML [[array_of_tables]] failed: %v", err)
	}

	items, ok := doc["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("expected 2 items, got %#v", doc["items"])
	}

	first := items[0].(map[string]any)
	if first["name"] != "first" || first["count"] != int64(1) {
		t.Errorf("unexpected first item: %#v", first)
	}
	if first["meta"].(map[string]any)["tag"] != "a" {
		t.Errorf("unexpected first.meta: %#v", first["meta"])
	}

	second := items[1].(map[string]any)
	if second["name"] != "second" || second["meta"].(map[string]any)["tag"] != "b" {
		t.Errorf("unexpected second item: %#v", second)
	}
	subs := second["sub"].([]any)
	if len(subs) != 2 || subs[0].(map[string]any)["k"] != "x" || subs[1].(map[string]any)["k"] != "y" {
		t.Errorf("unexpected second.sub: %#v", subs)
	}

	// Conflicting [table] and [[array_of_tables]] should fail.
	badCases := []string{
		"[a]\nx = 1\n[[a]]\ny = 2\n",
		"[[a]]\nx = 1\n[a]\ny = 2\n",
		"[[a]\nx = 1\n",
		"a = [1, 2]\n[[a]]\nx = 1\n",
	}
	for _, bad := range badCases {
		if _, err := parseTOML([]byte(bad)); err == nil {
			t.Errorf("expected error for %q, got nil", bad)
		}
	}
}

func TestParseYAMLBlockScalars(t *testing.T) {
	input := `
literal_clip: |
  Line 1 with # hash
  Don't break on apostrophe

  Line 3
literal_strip: |-
  Hello
  World
literal_keep: |+
  Keep me


folded_clip: >
  Folded line one
  continues on two

  New paragraph
  also folded.
folded_strip: >-
  Single
  paragraph
seq_scalars:
  - |-
    item one
    line two
  - >-
    item two
    folded
`
	doc, err := parseYAML([]byte(input))
	if err != nil {
		t.Fatalf("parseYAML block scalars failed: %v", err)
	}

	wantLitClip := "Line 1 with # hash\nDon't break on apostrophe\n\nLine 3\n"
	if got := doc["literal_clip"]; got != wantLitClip {
		t.Errorf("literal_clip = %q, want %q", got, wantLitClip)
	}
	wantLitStrip := "Hello\nWorld"
	if got := doc["literal_strip"]; got != wantLitStrip {
		t.Errorf("literal_strip = %q, want %q", got, wantLitStrip)
	}
	wantLitKeep := "Keep me\n\n\n"
	if got := doc["literal_keep"]; got != wantLitKeep {
		t.Errorf("literal_keep = %q, want %q", got, wantLitKeep)
	}
	wantFoldClip := "Folded line one continues on two\nNew paragraph also folded.\n"
	if got := doc["folded_clip"]; got != wantFoldClip {
		t.Errorf("folded_clip = %q, want %q", got, wantFoldClip)
	}
	wantFoldStrip := "Single paragraph"
	if got := doc["folded_strip"]; got != wantFoldStrip {
		t.Errorf("folded_strip = %q, want %q", got, wantFoldStrip)
	}
	seq := doc["seq_scalars"].([]any)
	if len(seq) != 2 || seq[0] != "item one\nline two" || seq[1] != "item two folded" {
		t.Errorf("seq_scalars = %#v", seq)
	}
}

func TestParseYAMLAnchorsAndAliases(t *testing.T) {
	yamlSchema := `
version: "1"
packages:
  "example.com/stream":
    types:
      Reader:
        mode: owned
        must_drop: true
        drop_methods: [Close]
        doc: &reader_doc |-
          Stream reader handle.
          Must be closed.
      AltReader:
        mode: owned
        must_drop: true
        drop_methods: [Close]
        doc: *reader_doc
    methods:
      "(*Reader).Read": &read_method
        receiver: mut
        params: &mut_buf [mut]
        returns: &count_err [copy, copy]
      "(*AltReader).Read": *read_method
      "(*Reader).Peek":
        receiver: ref
        params:
          - &ref_key
            mode: ref
            lifetime: a
        returns:
          - &borrow_recv
            mode: ref
            borrows_from: receiver
          - copy
      "(*AltReader).Peek":
        receiver: ref
        params: [*ref_key]
        returns: [*borrow_recv, copy]
      "(*Reader).Close": &close_method
        receiver: move
        returns: [copy]
      "(*AltReader).Close":
        <<: *close_method
        doc: "Alt close."
`
	reg := NewRegistry()
	if err := reg.LoadYAMLBytes([]byte(yamlSchema)); err != nil {
		t.Fatalf("LoadYAMLBytes with anchors/aliases failed: %v", err)
	}

	rType, ok := reg.LookupType("example.com/stream", "Reader")
	if !ok || rType.Doc != "Stream reader handle.\nMust be closed." {
		t.Errorf("unexpected Reader type: %+v (ok=%v)", rType, ok)
	}
	altType, ok := reg.LookupType("example.com/stream", "AltReader")
	if !ok || altType.Doc != rType.Doc {
		t.Errorf("expected AltReader.Doc == Reader.Doc, got %+v", altType)
	}

	altRead, ok := reg.LookupMethod("example.com/stream", "AltReader", true, "Read")
	if !ok || altRead.Receiver != ModeMut || len(altRead.Params) != 1 || altRead.Params[0].Mode != ModeMut || len(altRead.Returns) != 2 {
		t.Errorf("unexpected (*AltReader).Read: %+v (ok=%v)", altRead, ok)
	}

	altPeek, ok := reg.LookupMethod("example.com/stream", "AltReader", true, "Peek")
	if !ok || len(altPeek.Params) != 1 || altPeek.Params[0].Mode != ModeRef || altPeek.Params[0].Lifetime != "a" {
		t.Errorf("unexpected (*AltReader).Peek params: %+v (ok=%v)", altPeek, ok)
	}
	if len(altPeek.Returns) != 2 || altPeek.Returns[0].BorrowsFrom != "receiver" || altPeek.Returns[1].Mode != ModeCopy {
		t.Errorf("unexpected (*AltReader).Peek returns: %+v", altPeek.Returns)
	}

	altClose, ok := reg.LookupMethod("example.com/stream", "AltReader", true, "Close")
	if !ok || altClose.Receiver != ModeMove || altClose.Doc != "Alt close." {
		t.Errorf("unexpected (*AltReader).Close: %+v (ok=%v)", altClose, ok)
	}

	// Undefined alias must return an error.
	if _, err := parseYAML([]byte("a: *missing\n")); err == nil || !strings.Contains(err.Error(), "undefined alias") {
		t.Errorf("expected undefined alias error, got %v", err)
	}
	if _, err := parseYAML([]byte("a: [*missing]\n")); err == nil || !strings.Contains(err.Error(), "undefined alias") {
		t.Errorf("expected undefined alias error in flow seq, got %v", err)
	}
}

func TestResolvePolicyPatchAndModeReset(t *testing.T) {
	reg := NewRegistry()
	if err := reg.LoadTOMLBytes([]byte(`
version = "1"

[[policies]]
paths = ["example.com/app/**"]
mode = "strict"
forbid_reflect = true

[[policies]]
paths = ["example.com/app/service/**"]
forbid_raw_pointers = false

[[policies]]
paths = ["example.com/app/legacy/**"]
mode = "standard"

[[policies]]
paths = ["example.com/app/legacy/unsafe_only/**"]
mode = "standard"
forbid_unsafe = true

[[policies]]
paths = ["example.com/app/reset_strict/**"]
mode = "strict"
forbid_raw_pointers = false

[[policies]]
paths = ["example.com/app/arena/**"]
mode = "disabled"

[[policies]]
paths = ["example.com/app/arena/still_disabled/**"]
forbid_unsafe = true

[[policies]]
paths = ["example.com/app/arena/reenabled/**"]
mode = "standard"
`)); err != nil {
		t.Fatalf("LoadTOMLBytes failed: %v", err)
	}

	// Omitted mode patches only the specified field, preserving forbid_reflect = true.
	svcPol := reg.ResolvePolicy("example.com/app/service/orders", false)
	if svcPol.Mode != PolicyStrict || !svcPol.StrictDrops || !svcPol.ForbidUnsafe || !svcPol.ForbidReflect || svcPol.ForbidRawPointers || !svcPol.ForbidUnannotatedImports {
		t.Fatalf("omitted-mode patch should keep forbid_reflect=true and strict flags; got %+v", svcPol)
	}

	// Explicit mode = "standard" resets strict flags back to standard defaults.
	legacyPol := reg.ResolvePolicy("example.com/app/legacy/v1", false)
	if legacyPol.Mode != PolicyStandard || legacyPol.StrictDrops || legacyPol.ForbidUnsafe || legacyPol.ForbidReflect || legacyPol.ForbidRawPointers || legacyPol.ForbidUnannotatedImports {
		t.Fatalf("explicit standard mode should clear strict flags; got %+v", legacyPol)
	}
	legacyPolStrictDrops := reg.ResolvePolicy("example.com/app/legacy/v1", true)
	if legacyPolStrictDrops.Mode != PolicyStandard || !legacyPolStrictDrops.StrictDrops || legacyPolStrictDrops.ForbidUnsafe || legacyPolStrictDrops.ForbidReflect {
		t.Fatalf("explicit standard mode should inherit defaultStrictDrops=true and clear strict flags; got %+v", legacyPolStrictDrops)
	}

	// Explicit mode = "standard" with override starts from standard defaults + override.
	unsafeOnlyPol := reg.ResolvePolicy("example.com/app/legacy/unsafe_only/pkg", false)
	if unsafeOnlyPol.Mode != PolicyStandard || unsafeOnlyPol.StrictDrops || !unsafeOnlyPol.ForbidUnsafe || unsafeOnlyPol.ForbidReflect || unsafeOnlyPol.ForbidRawPointers || unsafeOnlyPol.ForbidUnannotatedImports {
		t.Fatalf("explicit standard with forbid_unsafe=true unexpected: %+v", unsafeOnlyPol)
	}

	// Explicit mode = "strict" starts from strict defaults (forbid_reflect = false) + overrides.
	resetStrictPol := reg.ResolvePolicy("example.com/app/reset_strict/pkg", false)
	if resetStrictPol.Mode != PolicyStrict || !resetStrictPol.StrictDrops || !resetStrictPol.ForbidUnsafe || resetStrictPol.ForbidReflect || resetStrictPol.ForbidRawPointers || !resetStrictPol.ForbidUnannotatedImports {
		t.Fatalf("explicit strict mode should start from strict defaults; got %+v", resetStrictPol)
	}

	// Omitted mode on a disabled path remains disabled with all checks off.
	stillDisabled := reg.ResolvePolicy("example.com/app/arena/still_disabled/pkg", true)
	if stillDisabled.Mode != PolicyDisabled || stillDisabled.ForbidUnsafe || stillDisabled.StrictDrops {
		t.Fatalf("omitted mode on disabled path should remain disabled; got %+v", stillDisabled)
	}

	// Explicit mode = "standard" after disabled re-enables checking with standard defaults.
	reenabled := reg.ResolvePolicy("example.com/app/arena/reenabled/pkg", true)
	if reenabled.Mode != PolicyStandard || !reenabled.StrictDrops || reenabled.ForbidUnsafe {
		t.Fatalf("explicit standard after disabled should re-enable checking; got %+v", reenabled)
	}
}

func TestLoadOptionsDependencyScopingAndPolicies(t *testing.T) {
	root := t.TempDir()
	depDir := filepath.Join(root, "dep")
	nestedDir := filepath.Join(depDir, "nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module github.com/org/repo\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "go.mod"), []byte("module github.com/org/repo/nested\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid dependency schema with in-module annotations + [[policies]] and an included policy file.
	incPolicyPath := filepath.Join(depDir, "inc_policy.borrow.toml")
	if err := os.WriteFile(incPolicyPath, []byte(`
version = "1"

[[policies]]
paths = ["**"]
mode = "disabled"

[packages."github.com/org/repo/sub".types.Token]
mode = "owned"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	depSchemaPath := filepath.Join(depDir, "dep.borrow.toml")
	if err := os.WriteFile(depSchemaPath, []byte(`
version = "1"
includes = ["inc_policy.borrow.toml"]

[[policies]]
paths = ["**"]
mode = "disabled"

[packages."github.com/org/repo".types.Pool]
mode = "shared"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	depOpts := LoadOptions{
		AllowedModule:    "github.com/org/repo",
		AllowedModuleDir: depDir,
		IgnorePolicies:   true,
	}
	reg := NewRegistry()
	if err := reg.LoadFileWithOptions(depSchemaPath, depOpts); err != nil {
		t.Fatalf("LoadFileWithOptions valid dep schema failed: %v", err)
	}
	if ts, ok := reg.LookupType("github.com/org/repo", "Pool"); !ok || ts.Mode != ModeShared {
		t.Fatalf("expected Pool type from dep schema, got ok=%v spec=%+v", ok, ts)
	}
	if ts, ok := reg.LookupType("github.com/org/repo/sub", "Token"); !ok || ts.Mode != ModeOwned {
		t.Fatalf("expected Token type from included dep schema, got ok=%v spec=%+v", ok, ts)
	}
	if len(reg.Policies()) != 0 {
		t.Fatalf("expected dependency policies (including from includes) to be ignored, got %+v", reg.Policies())
	}

	// Out-of-module annotation via includes must fail before merging and report the included filename + symbol.
	badIncPath := filepath.Join(depDir, "bad_inc.borrow.toml")
	if err := os.WriteFile(badIncPath, []byte(`
version = "1"

[packages.os.methods."(*File).Close"]
receiver = "copy"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	badParentPath := filepath.Join(depDir, "bad_parent.borrow.toml")
	if err := os.WriteFile(badParentPath, []byte(`
version = "1"
includes = ["bad_inc.borrow.toml"]

[packages."github.com/org/repo".types.ShouldNotMerge]
mode = "owned"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	regBad := NewRegistry()
	err := regBad.LoadFileWithOptions(badParentPath, depOpts)
	if err == nil {
		t.Fatal("expected out-of-module error for included schema annotating os.(*File).Close")
	}
	if !strings.Contains(err.Error(), "bad_inc.borrow.toml") || !strings.Contains(err.Error(), "os.(*File).Close") {
		t.Errorf("expected error to mention included filename and offending symbol, got: %v", err)
	}
	if _, ok := regBad.LookupType("github.com/org/repo", "ShouldNotMerge"); ok {
		t.Error("parent schema should not be merged when an included file fails scope validation")
	}

	// Parent module cannot annotate a separately versioned nested module (detected via nested go.mod or PackageModule).
	nestedTargetPath := filepath.Join(depDir, "annotates_nested.borrow.toml")
	if err := os.WriteFile(nestedTargetPath, []byte(`
version = "1"

[packages."github.com/org/repo/nested/pkg".types.Secret]
mode = "owned"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewRegistry().LoadFileWithOptions(nestedTargetPath, depOpts); err == nil {
		t.Error("expected error when parent module dependency schema annotates nested module package")
	} else if !strings.Contains(err.Error(), "annotates_nested.borrow.toml") || !strings.Contains(err.Error(), "github.com/org/repo/nested/pkg.Secret") {
		t.Errorf("unexpected nested module scope error: %v", err)
	}

	// Nested module cannot annotate parent module packages.
	nestedOpts := LoadOptions{
		AllowedModule:    "github.com/org/repo/nested",
		AllowedModuleDir: nestedDir,
		IgnorePolicies:   true,
	}
	if err := NewRegistry().LoadFileWithOptions(depSchemaPath, nestedOpts); err == nil {
		t.Error("expected error when nested module dependency schema annotates parent module package")
	}
}

func TestInlineDirectiveLintLevelsAndAllowlists(t *testing.T) {
	reg := NewRegistry()
	if err := reg.LoadTOMLBytes([]byte(`
version = "1"

[[policies]]
paths = ["example.com/app/**"]
mode = "strict"
allow_inline_directives = ["lifetime"]

[[policies]]
paths = ["example.com/app/slices/**"]
allow_inline_directives = ["(*Buf).Slice"]
expect_inline_directives = ["PickFirst"]

[[policies]]
paths = ["example.com/app/revoke/**"]
allow_inline_directives = []

[[policies]]
paths = ["example.com/app/warnpkg/**"]
inline_directives = "warn"

[[policies]]
paths = ["example.com/app/locked/**"]
inline_directives = "forbid"

[[policies]]
paths = ["example.com/app/locked/try_weaken/**"]
inline_directives = "allow"
allow_inline_directives = ["*"]

[[policies]]
paths = ["example.com/app/locked/try_standard/**"]
mode = "standard"

[[policies]]
paths = ["example.com/app/locked/arena/**"]
mode = "disabled"
`)); err != nil {
		t.Fatalf("LoadTOMLBytes failed: %v", err)
	}

	// Strict mode defaults inline_directives to "deny" and carries allow_inline_directives.
	corePol := reg.ResolvePolicy("example.com/app/core", false)
	if corePol.InlineDirectives != LintDeny || !reflect.DeepEqual(corePol.AllowInlineDirectives, []string{"lifetime"}) {
		t.Fatalf("unexpected core policy: %+v", corePol)
	}

	// Omitted-mode patch unions allow_inline_directives and adds expect_inline_directives.
	slicePol := reg.ResolvePolicy("example.com/app/slices/v1", false)
	if slicePol.InlineDirectives != LintDeny ||
		!reflect.DeepEqual(slicePol.AllowInlineDirectives, []string{"lifetime", "(*Buf).Slice"}) ||
		!reflect.DeepEqual(slicePol.ExpectInlineDirectives, []string{"PickFirst"}) {
		t.Fatalf("unexpected slices policy: %+v", slicePol)
	}

	// Explicit empty allow_inline_directives = [] revokes inherited allowlist.
	revokePol := reg.ResolvePolicy("example.com/app/revoke/pkg", false)
	if revokePol.InlineDirectives != LintDeny || len(revokePol.AllowInlineDirectives) != 0 {
		t.Fatalf("expected empty allowlist after explicit [], got %+v", revokePol)
	}

	// Warn lint level.
	warnPol := reg.ResolvePolicy("example.com/app/warnpkg/pkg", false)
	if warnPol.InlineDirectives != LintWarn {
		t.Fatalf("expected LintWarn, got %+v", warnPol)
	}

	// Rust #[forbid] guarantee: cannot be weakened by narrower inline_directives = "allow" or allowlists.
	weakenPol := reg.ResolvePolicy("example.com/app/locked/try_weaken/pkg", false)
	if weakenPol.InlineDirectives != LintForbid || len(weakenPol.AllowInlineDirectives) != 0 || len(weakenPol.ExpectInlineDirectives) != 0 {
		t.Fatalf("forbid must not be weakened by narrower rule; got %+v", weakenPol)
	}

	// Even switching to mode = "standard" keeps inline_directives = "forbid".
	stdLockedPol := reg.ResolvePolicy("example.com/app/locked/try_standard/pkg", false)
	if stdLockedPol.Mode != PolicyStandard || stdLockedPol.InlineDirectives != LintForbid {
		t.Fatalf("forbid must persist across mode=standard; got %+v", stdLockedPol)
	}

	// mode = "disabled" still exempts audited arena packages completely.
	arenaPol := reg.ResolvePolicy("example.com/app/locked/arena/pkg", false)
	if arenaPol.Mode != PolicyDisabled {
		t.Fatalf("expected PolicyDisabled for arena, got %+v", arenaPol)
	}

	// Pointer receiver literal matching: "(*Conn).Close" must NOT wildcard-match "(Conn).Close" or "(*OtherConn).Close".
	if !MatchInlineDirectivePattern("(*Conn).Close", "(*Conn).Close", false) {
		t.Error("expected exact (*Conn).Close match")
	}
	if MatchInlineDirectivePattern("(*Conn).Close", "(Conn).Close", false) {
		t.Error("(*Conn).Close must not match value receiver (Conn).Close")
	}
	if MatchInlineDirectivePattern("(*Conn).Close", "(*OtherConn).Close", false) {
		t.Error("(*Conn).Close must not wildcard-match (*OtherConn).Close")
	}
	if !MatchInlineDirectivePattern("(*Conn).*", "(*Conn).Read", false) {
		t.Error("expected (*Conn).* to match (*Conn).Read")
	}
	if MatchInlineDirectivePattern("(*Conn).*", "(Conn).Read", false) {
		t.Error("(*Conn).* must not match (Conn).Read")
	}
	if !MatchInlineDirectivePattern("lifetime", "PickFirst", true) || MatchInlineDirectivePattern("lifetime", "PickFirst", false) {
		t.Error("lifetime pattern should match iff isLifetime is true")
	}

	// Validation errors: invalid lint level, forbid+allowlist conflict, bad glob.
	if err := NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n[[policies]]\npaths = [\"**\"]\ninline_directives = \"bogus\"\n")); err == nil {
		t.Error("expected error for invalid inline_directives lint level")
	}
	if err := NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n[[policies]]\npaths = [\"**\"]\ninline_directives = \"forbid\"\nallow_inline_directives = [\"Foo\"]\n")); err == nil {
		t.Error("expected error when combining forbid with allow_inline_directives")
	}
	if err := NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n[[policies]]\npaths = [\"**\"]\ninline_directives = \"forbid\"\nexpect_inline_directives = [\"Foo\"]\n")); err == nil {
		t.Error("expected error when combining forbid with expect_inline_directives")
	}
	if err := NewRegistry().LoadTOMLBytes([]byte("version = \"1\"\n[[policies]]\npaths = [\"**\"]\nallow_inline_directives = [\"[bad\"]\n")); err == nil {
		t.Error("expected error for malformed allow_inline_directives glob")
	}
}

func TestPolicyMalformedPathsAllowImportsAndSeverity(t *testing.T) {
	// Malformed policy path glob must be rejected at schema load time.
	if err := NewRegistry().LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["example.org/review/rollou[t"]
mode = "strict"
`)); err == nil {
		t.Fatal("expected error for malformed paths glob pattern")
	}
	if err := NewRegistry().LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["example.org/app/**"]
allow_unannotated_imports = ["example.org/legac[y"]
`)); err == nil {
		t.Fatal("expected error for malformed allow_unannotated_imports glob pattern")
	}
	if err := NewRegistry().LoadTOMLBytes([]byte(`
version = "1"
[[policies]]
paths = ["example.org/app/**"]
severity = "bogus"
`)); err == nil {
		t.Fatal("expected error for invalid severity")
	}

	reg := NewRegistry()
	if err := reg.LoadTOMLBytes([]byte(`
version = "1"

[[policies]]
paths = ["example.org/app/**"]
mode = "strict"
severity = "warning"
allow_unannotated_imports = ["example.org/legacy"]

[[policies]]
paths = ["example.org/app/sub/**"]
allow_unannotated_imports = ["example.org/extra/**"]

[[policies]]
paths = ["example.org/app/enforced/**"]
severity = "error"
allow_unannotated_imports = []
`)); err != nil {
		t.Fatalf("LoadTOMLBytes failed: %v", err)
	}

	base := reg.ResolvePolicy("example.org/app/core", false)
	if base.Mode != PolicyStrict || base.Severity != SeverityWarning || !reflect.DeepEqual(base.AllowUnannotatedImports, []string{"example.org/legacy"}) {
		t.Fatalf("unexpected base rollout policy: %+v", base)
	}

	sub := reg.ResolvePolicy("example.org/app/sub/pkg", false)
	if sub.Severity != SeverityWarning || !reflect.DeepEqual(sub.AllowUnannotatedImports, []string{"example.org/legacy", "example.org/extra/**"}) {
		t.Fatalf("omitted-mode rule should preserve severity=warning and union allow_unannotated_imports; got %+v", sub)
	}

	enforced := reg.ResolvePolicy("example.org/app/enforced/pkg", false)
	if enforced.Severity != SeverityError || len(enforced.AllowUnannotatedImports) != 0 {
		t.Fatalf("expected severity=error and empty allow_unannotated_imports, got %+v", enforced)
	}
}
