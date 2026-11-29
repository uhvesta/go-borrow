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
		"bufio",
		"bytes",
		"context",
		"database/sql",
		"encoding/json",
		"fmt",
		"io",
		"maps",
		"net/http",
		"os",
		"slices",
		"strings",
		"sync",
		"time",
	}
	gotPkgs := reg.Packages()
	if !reflect.DeepEqual(gotPkgs, expectedPkgs) {
		t.Errorf("Packages() = %v, want %v", gotPkgs, expectedPkgs)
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

	// io.LimitReader borrows from param:0
	limitReader, ok := reg.LookupFunc("io", "LimitReader")
	if !ok {
		t.Fatal("expected io.LimitReader func spec")
	}
	if len(limitReader.Returns) != 1 || limitReader.Returns[0].Mode != ModeRef || limitReader.Returns[0].BorrowsFrom != "param:0" {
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

[packages."example.com/pkg".methods."(Dual).Do"]
receiver = "ref"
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
		t.Errorf("expected (*Dual).Do to win for isPtr=true, got %+v", ms)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", false, "Do"); !ok || ms.Receiver != ModeRef {
		t.Errorf("expected (Dual).Do to win for isPtr=false, got %+v", ms)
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


