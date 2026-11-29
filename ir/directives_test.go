package ir

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/uhvesta/go-borrow/schema"
)

func parseASTFile(t *testing.T, src string) *ast.File {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parser.ParseFile failed: %v", err)
	}
	return file
}

func TestExtractDirectivesTypesFunctionsAndMethods(t *testing.T) {
	src := `package mypkg

// Handle is an owned OS resource.
//borrow:owned must_drop drop=Close
type Handle struct{}

// Tx is a database transaction with two drop methods.
// borrow:owned must_drop drop=Commit,Rollback
type Tx struct{}

// Point is a copyable value type.
//borrow:copy
type Point struct{ X, Y int }

// Config is a thread-safe immutable shared handle.
//borrow:shared
type Config struct{}

type (
	//borrow:owned must_drop drop=Release
	Lease struct{}

	//borrow:copy
	Token int
)

// Open creates a new owned Handle.
//borrow:params=copy returns=owned,copy
func Open(path string) (*Handle, error) { return nil, nil }

// ChooseFirst disambiguates which borrowed parameter the return value aliases.
//borrow:params=ref,ref returns=ref:param:0
func ChooseFirst(a, b *Handle) *Handle { return a }

// MutSecond returns a mutable borrow tied to parameter 1.
//borrow:params=ref,mut returns=mut:param:1,copy
func MutSecond(a, b *Handle) (*Handle, error) { return b, nil }

// JoinAll accepts a variadic slice of borrowed handles.
//borrow:params=copy,ref... returns=copy
func JoinAll(sep string, hs ...*Handle) string { return "" }

// Get returns a borrow tied to the receiver.
//borrow:recv=ref params=copy returns=ref:receiver
func (h *Handle) Get(key string) *Handle { return h }

// Close consumes the handle.
//borrow:recv=move returns=copy
func (h *Handle) Close() error { return nil }

// ValueMethod uses a value receiver and multi-line directives.
//borrow:recv=copy
//borrow:params=copy
//borrow:returns=copy
func (p Point) Scale(k int) Point { return p }

type Box[T any] struct{ val T }

//borrow:recv=ref returns=ref:receiver
func (b *Box[T]) Peek() *T { return &b.val }
`

	file := parseASTFile(t, src)
	reg := schema.NewRegistry()
	pkgPath := "github.com/example/mypkg"

	if err := ExtractFileDirectives(pkgPath, file, reg); err != nil {
		t.Fatalf("ExtractFileDirectives failed: %v", err)
	}

	// Verify types.
	handleSpec, ok := reg.LookupType(pkgPath, "Handle")
	if !ok {
		t.Fatalf("Handle type spec not found")
	}
	if handleSpec.Mode != schema.ModeOwned || !handleSpec.MustDrop || !slices.Equal(handleSpec.DropMethods, []string{"Close"}) {
		t.Errorf("Handle spec = %+v, want owned/must_drop/[Close]", handleSpec)
	}

	txSpec, ok := reg.LookupType(pkgPath, "Tx")
	if !ok {
		t.Fatalf("Tx type spec not found")
	}
	if txSpec.Mode != schema.ModeOwned || !txSpec.MustDrop || !slices.Equal(txSpec.DropMethods, []string{"Commit", "Rollback"}) {
		t.Errorf("Tx spec = %+v, want owned/must_drop/[Commit Rollback]", txSpec)
	}

	pointSpec, ok := reg.LookupType(pkgPath, "Point")
	if !ok || pointSpec.Mode != schema.ModeCopy || pointSpec.MustDrop {
		t.Errorf("Point spec = %+v (ok=%v), want copy/!must_drop", pointSpec, ok)
	}

	cfgSpec, ok := reg.LookupType(pkgPath, "Config")
	if !ok || cfgSpec.Mode != schema.ModeShared {
		t.Errorf("Config spec = %+v (ok=%v), want shared", cfgSpec, ok)
	}

	leaseSpec, ok := reg.LookupType(pkgPath, "Lease")
	if !ok || leaseSpec.Mode != schema.ModeOwned || !leaseSpec.MustDrop || !slices.Equal(leaseSpec.DropMethods, []string{"Release"}) {
		t.Errorf("Lease spec = %+v (ok=%v), want owned/must_drop/[Release]", leaseSpec, ok)
	}

	tokenSpec, ok := reg.LookupType(pkgPath, "Token")
	if !ok || tokenSpec.Mode != schema.ModeCopy {
		t.Errorf("Token spec = %+v (ok=%v), want copy", tokenSpec, ok)
	}

	// Verify functions.
	openSpec, ok := reg.LookupFunc(pkgPath, "Open")
	if !ok {
		t.Fatalf("Open func spec not found")
	}
	if len(openSpec.Params) != 1 || openSpec.Params[0].Mode != schema.ModeCopy {
		t.Errorf("Open params = %+v, want [copy]", openSpec.Params)
	}
	if len(openSpec.Returns) != 2 || openSpec.Returns[0].Mode != schema.ModeOwned || openSpec.Returns[1].Mode != schema.ModeCopy {
		t.Errorf("Open returns = %+v, want [owned, copy]", openSpec.Returns)
	}

	chooseSpec, ok := reg.LookupFunc(pkgPath, "ChooseFirst")
	if !ok {
		t.Fatalf("ChooseFirst func spec not found")
	}
	if len(chooseSpec.Params) != 2 || chooseSpec.Params[0].Mode != schema.ModeRef || chooseSpec.Params[1].Mode != schema.ModeRef {
		t.Errorf("ChooseFirst params = %+v, want [ref, ref]", chooseSpec.Params)
	}
	if len(chooseSpec.Returns) != 1 || chooseSpec.Returns[0].Mode != schema.ModeRef || chooseSpec.Returns[0].BorrowsFrom != "param:0" {
		t.Errorf("ChooseFirst returns = %+v, want [{ref param:0}]", chooseSpec.Returns)
	}

	mutSecSpec, ok := reg.LookupFunc(pkgPath, "MutSecond")
	if !ok {
		t.Fatalf("MutSecond func spec not found")
	}
	if len(mutSecSpec.Returns) != 2 ||
		mutSecSpec.Returns[0].Mode != schema.ModeMut || mutSecSpec.Returns[0].BorrowsFrom != "param:1" ||
		mutSecSpec.Returns[1].Mode != schema.ModeCopy || mutSecSpec.Returns[1].BorrowsFrom != "" {
		t.Errorf("MutSecond returns = %+v, want [{mut param:1}, {copy \"\"}]", mutSecSpec.Returns)
	}

	joinSpec, ok := reg.LookupFunc(pkgPath, "JoinAll")
	if !ok {
		t.Fatalf("JoinAll func spec not found")
	}
	if len(joinSpec.Params) != 2 ||
		joinSpec.Params[0].Mode != schema.ModeCopy || joinSpec.Params[0].Variadic ||
		joinSpec.Params[1].Mode != schema.ModeRef || !joinSpec.Params[1].Variadic {
		t.Errorf("JoinAll params = %+v, want [copy, ref(variadic)]", joinSpec.Params)
	}

	// Verify methods.
	getSpec, ok := reg.LookupMethod(pkgPath, "Handle", true, "Get")
	if !ok {
		t.Fatalf("(*Handle).Get method spec not found")
	}
	if getSpec.Receiver != schema.ModeRef || len(getSpec.Params) != 1 || getSpec.Params[0].Mode != schema.ModeCopy {
		t.Errorf("(*Handle).Get recv/params = %+v, want recv=ref params=[copy]", getSpec)
	}
	if len(getSpec.Returns) != 1 || getSpec.Returns[0].Mode != schema.ModeRef || getSpec.Returns[0].BorrowsFrom != "receiver" {
		t.Errorf("(*Handle).Get returns = %+v, want [{ref receiver}]", getSpec.Returns)
	}

	closeSpec, ok := reg.LookupMethod(pkgPath, "Handle", true, "Close")
	if !ok || closeSpec.Receiver != schema.ModeMove {
		t.Errorf("(*Handle).Close = %+v (ok=%v), want recv=move", closeSpec, ok)
	}

	scaleSpec, ok := reg.LookupMethod(pkgPath, "Point", false, "Scale")
	if !ok || scaleSpec.Receiver != schema.ModeCopy || len(scaleSpec.Params) != 1 || len(scaleSpec.Returns) != 1 {
		t.Errorf("(Point).Scale = %+v (ok=%v), want recv=copy params=[copy] returns=[copy]", scaleSpec, ok)
	}

	peekSpec, ok := reg.LookupMethod(pkgPath, "Box", true, "Peek")
	if !ok || peekSpec.Receiver != schema.ModeRef || len(peekSpec.Returns) != 1 || peekSpec.Returns[0].BorrowsFrom != "receiver" {
		t.Errorf("(*Box).Peek = %+v (ok=%v), want recv=ref returns=[ref:receiver]", peekSpec, ok)
	}
}

func TestExtractDirectivesNoDirectivesIsNoOp(t *testing.T) {
	src := `package plain

// Regular doc comment without directives.
type Plain struct{}

// Regular function comment.
func Helper(x int) int { return x }
`
	file := parseASTFile(t, src)
	reg := schema.NewRegistry()
	if err := ExtractFileDirectives("example.com/plain", file, reg); err != nil {
		t.Fatalf("ExtractFileDirectives returned error on plain file: %v", err)
	}
	if len(reg.Packages()) != 0 {
		t.Errorf("expected empty registry, got packages %v", reg.Packages())
	}
}

func TestExtractDirectivesErrors(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantSub string
	}{
		{
			name: "missing type mode",
			src: `package p
//borrow:must_drop drop=Close
type Bad struct{}
`,
			wantSub: "missing ownership mode",
		},
		{
			name: "duplicate type mode",
			src: `package p
//borrow:owned copy
type Bad struct{}
`,
			wantSub: "duplicate ownership mode",
		},
		{
			name: "unknown type token",
			src: `package p
//borrow:owned bogus=1
type Bad struct{}
`,
			wantSub: "unrecognized //borrow: token",
		},
		{
			name: "recv on package function",
			src: `package p
//borrow:recv=ref returns=copy
func Bad() int { return 0 }
`,
			wantSub: "only valid on methods",
		},
		{
			name: "invalid receiver mode",
			src: `package p
type T struct{}
//borrow:recv=owned
func (t *T) Bad() {}
`,
			wantSub: "invalid receiver mode",
		},
		{
			name: "non-final variadic param",
			src: `package p
//borrow:params=ref...,copy
func Bad(a ...int) {}
`,
			wantSub: "only the last parameter may be variadic",
		},
		{
			name: "borrows_from param out of range",
			src: `package p
//borrow:params=ref,ref returns=ref:param:2
func Bad(a, b *int) *int { return a }
`,
			wantSub: "out of range",
		},
		{
			name: "borrows_from receiver on package function",
			src: `package p
//borrow:params=ref returns=ref:receiver
func Bad(a *int) *int { return a }
`,
			wantSub: "only valid on methods",
		},
		{
			name: "directive on grouped type header",
			src: `package p
//borrow:owned
type (
	A struct{}
	B struct{}
)
`,
			wantSub: "individual type specs",
		},
		{
			name: "unknown func key",
			src: `package p
//borrow:foo=bar
func Bad() {}
`,
			wantSub: "unrecognized //borrow: key",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file := parseASTFile(t, tc.src)
			reg := schema.NewRegistry()
			err := ExtractFileDirectives("example.com/p", file, reg)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestExtractDirectivesNilRegistry(t *testing.T) {
	file := parseASTFile(t, "package p\n//borrow:copy\ntype T struct{}\n")
	if err := ExtractFileDirectives("example.com/p", file, nil); err == nil {
		t.Fatal("expected error for nil registry, got nil")
	}
}

func TestScanDirectives(t *testing.T) {
	src := `package p

//borrow:owned must_drop drop=Close
type Handle struct{}

//borrow:returns=owned
func Open() *Handle { return nil }

//borrow:recv=move
func (h *Handle) Close() {}
`
	file := parseASTFile(t, src)
	dirs, err := ScanDirectives("example.com/p", []*ast.File{file})
	if err != nil {
		t.Fatalf("ScanDirectives failed: %v", err)
	}
	if len(dirs) != 3 {
		t.Fatalf("expected 3 directives, got %d (%+v)", len(dirs), dirs)
	}
	want := []struct {
		kind   string
		symbol string
	}{
		{"type", "Handle"},
		{"func", "Open"},
		{"method", "(*Handle).Close"},
	}
	for i, w := range want {
		if dirs[i].Kind != w.kind || dirs[i].Symbol != w.symbol || !dirs[i].Pos.IsValid() {
			t.Errorf("dirs[%d] = %+v, want kind=%q symbol=%q with valid Pos", i, dirs[i], w.kind, w.symbol)
		}
	}
}
