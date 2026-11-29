package schema

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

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

func TestParamAndReturnSpecJSON(t *testing.T) {
	t.Run("ParamSpec shorthand and object", func(t *testing.T) {
		raw := `["ref", {"mode": "mut", "lifetime": "a", "escapes": true, "variadic": true}]`
		var params []ParamSpec
		if err := json.Unmarshal([]byte(raw), &params); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		want := []ParamSpec{
			{Mode: ModeRef},
			{Mode: ModeMut, Lifetime: "a", Escapes: true, Variadic: true},
		}
		if !reflect.DeepEqual(params, want) {
			t.Errorf("got %+v, want %+v", params, want)
		}

		// Round-trip marshal/unmarshal
		encoded, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		var decoded []ParamSpec
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("round-trip Unmarshal failed: %v", err)
		}
		if !reflect.DeepEqual(decoded, want) {
			t.Errorf("round-trip got %+v, want %+v", decoded, want)
		}
	})

	t.Run("ReturnSpec shorthand and object", func(t *testing.T) {
		raw := `["owned", {"mode": "ref", "borrows_from": "receiver"}, {"mode": "mut", "borrows_from": "param:0"}]`
		var rets []ReturnSpec
		if err := json.Unmarshal([]byte(raw), &rets); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		want := []ReturnSpec{
			{Mode: ModeOwned},
			{Mode: ModeRef, BorrowsFrom: "receiver"},
			{Mode: ModeMut, BorrowsFrom: "param:0"},
		}
		if !reflect.DeepEqual(rets, want) {
			t.Errorf("got %+v, want %+v", rets, want)
		}

		encoded, err := json.Marshal(rets)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		var decoded []ReturnSpec
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("round-trip Unmarshal failed: %v", err)
		}
		if !reflect.DeepEqual(decoded, want) {
			t.Errorf("round-trip got %+v, want %+v", decoded, want)
		}
	})

	t.Run("Invalid JSON types fail", func(t *testing.T) {
		var p ParamSpec
		if err := json.Unmarshal([]byte(`123`), &p); err == nil {
			t.Error("expected error unmarshaling number into ParamSpec")
		}
		var r ReturnSpec
		if err := json.Unmarshal([]byte(`[1,2]`), &r); err == nil {
			t.Error("expected error unmarshaling array into ReturnSpec")
		}
	})
}

func TestLookupMethodFallback(t *testing.T) {
	reg := NewRegistry()
	err := reg.LoadBytes([]byte(`{
		"version": "1",
		"packages": {
			"example.com/pkg": {
				"methods": {
					"(*Conn).Write": {"receiver": "mut", "params": ["ref"]},
					"(Point).Norm": {"receiver": "ref", "returns": ["copy"]},
					"(*Dual).Do": {"receiver": "mut"},
					"(Dual).Do": {"receiver": "ref"}
				}
			}
		}
	}`))
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}

	// Exact pointer match
	if ms, ok := reg.LookupMethod("example.com/pkg", "Conn", true, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("exact ptr lookup failed: %+v, ok=%v", ms, ok)
	}
	// Value lookup falls back to pointer method
	if ms, ok := reg.LookupMethod("example.com/pkg", "Conn", false, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("value->ptr fallback failed: %+v, ok=%v", ms, ok)
	}
	// Exact value match
	if ms, ok := reg.LookupMethod("example.com/pkg", "Point", false, "Norm"); !ok || ms.Receiver != ModeRef {
		t.Errorf("exact value lookup failed: %+v, ok=%v", ms, ok)
	}
	// Pointer lookup falls back to value method
	if ms, ok := reg.LookupMethod("example.com/pkg", "Point", true, "Norm"); !ok || ms.Receiver != ModeRef {
		t.Errorf("ptr->value fallback failed: %+v, ok=%v", ms, ok)
	}
	// Leading * in type name is normalized
	if ms, ok := reg.LookupMethod("example.com/pkg", "*Conn", false, "Write"); !ok || ms.Receiver != ModeMut {
		t.Errorf("leading * lookup failed: %+v, ok=%v", ms, ok)
	}
	// Exact match takes precedence when both forms exist
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", true, "Do"); !ok || ms.Receiver != ModeMut {
		t.Errorf("expected (*Dual).Do to win for isPtr=true, got %+v", ms)
	}
	if ms, ok := reg.LookupMethod("example.com/pkg", "Dual", false, "Do"); !ok || ms.Receiver != ModeRef {
		t.Errorf("expected (Dual).Do to win for isPtr=false, got %+v", ms)
	}
	// Missing lookups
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

	// Override os.File without wiping out other os symbols
	override := `{
		"version": "1",
		"packages": {
			"os": {
				"types": {
					"File": {
						"mode": "owned",
						"must_drop": false
					}
				}
			},
			"github.com/custom/lib": {
				"functions": {
					"Consume": {
						"params": ["move"],
						"returns": ["copy"]
					}
				}
			}
		}
	}`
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

	// Existing untouched os symbol should still be present
	if _, ok := reg.LookupFunc("os", "Open"); !ok {
		t.Error("expected os.Open to remain registered after partial package override")
	}

	// New third-party package symbol should be present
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

	file1 := filepath.Join(dir, "01-base.borrow.json")
	file2 := filepath.Join(dir, "02-override.borrow.json")
	ignored := filepath.Join(dir, "notes.json")

	if err := os.WriteFile(file1, []byte(`{
		"version": "1",
		"packages": {
			"example.com/a": {
				"types": {"Handle": {"mode": "owned", "must_drop": true, "drop_methods": ["Close"]}}
			}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file2, []byte(`{
		"version": "1",
		"packages": {
			"example.com/a": {
				"types": {"Handle": {"mode": "shared"}}
			}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(ignored, []byte(`not valid json`), 0o600); err != nil {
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

	if err := reg.LoadFile(filepath.Join(dir, "does-not-exist.borrow.json")); err == nil {
		t.Error("expected error loading nonexistent file")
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

func TestJSONSchemaFileIsValid(t *testing.T) {
	data, err := os.ReadFile("schema.json")
	if err != nil {
		t.Fatalf("reading schema.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("schema.json is not valid JSON: %v", err)
	}
	if got, _ := doc["$schema"].(string); got != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("schema.json $schema = %q, want Draft 2020-12", got)
	}
}
