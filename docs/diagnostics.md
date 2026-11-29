# Diagnostics

Every finding go-borrow reports has a stable code from `E001` to `E016`. The codes fall into three groups:

- **E001–E011** come from borrow checking each function body. They are always on, except E008, which requires strict drops.
- **E012–E015** come from [policies](policies.md) and are reported only when a policy enables them.
- **E016** reports a schema entry that does not match the Go code it describes.

The examples on this page come from the go-borrow binary built from this repository. Each example is its own package (`e001`, `e002`, …) in a module named `example.com/app`. Output paths are relative to the module root.

## Output format

Text output (the default) prints one line per diagnostic, followed by its notes:

```
file:line:col: severity[CODE]: message
  note: file:line:col: note message
```

`severity` is `error` or `warning`. A policy with `severity = "warning"` downgrades errors to warnings, except E015 under `inline_directives = "forbid"`. Diagnostics with no source position, such as `-check-schema` findings, omit the `file:line:col:` prefix.

With `-json`, go-borrow prints an array instead:

```json
[
  {
    "package": "example.com/app/e003",
    "function": "Conflict",
    "code": "E003",
    "severity": "error",
    "position": "e003/e003.go:10:7",
    "message": "cannot borrow \"cfg\" as mutable because it is also borrowed as immutable",
    "notes": [
      {"position": "e003/e003.go:9:7", "message": "immutable borrow created here"},
      {"position": "e003/e003.go:12:6", "message": "borrow later used here"}
    ]
  }
]
```

| Exit code | Meaning |
| --- | --- |
| `0` | No error-severity diagnostics (warnings may be present). |
| `1` | At least one error-severity diagnostic. |
| `2` | Usage error, package load failure, or invalid schema or policy file. |

Within a function, each `(code, position)` pair is reported once. Diagnostics are sorted by position, then code, then message.

## Summary

| Code | Name | Enabled by |
| --- | --- | --- |
| [E001](#e001-use-after-move) | Use after move | always |
| [E002](#e002-double-move) | Double move | always |
| [E003](#e003-borrow-conflict) | Borrow conflict | always |
| [E004](#e004-mutate-while-borrowed) | Mutate while borrowed | always |
| [E005](#e005-read-while-mutably-borrowed) | Read while mutably borrowed | always |
| [E006](#e006-move-while-borrowed) | Move while borrowed | always |
| [E007](#e007-dangling-borrow) | Dangling borrow | always |
| [E008](#e008-must-drop-leak) | Must-drop leak | `-strict-drops` or `strict_drops` / `mode = "strict"` |
| [E009](#e009-goroutine-borrow-escape) | Goroutine borrow escape | always |
| [E010](#e010-shallow-copy-alias) | Shallow-copy alias | always |
| [E011](#e011-raw-pointer-escape) | Raw-pointer escape | always |
| [E012](#e012-forbidden-unsafe-or-reflect) | Forbidden `unsafe` / `reflect` | `forbid_unsafe`, `forbid_reflect`, `mode = "strict"` (unsafe only) |
| [E013](#e013-forbidden-raw-pointer) | Forbidden raw pointer | `forbid_raw_pointers`, `mode = "strict"` |
| [E014](#e014-unannotated-import) | Unannotated import | `forbid_unannotated_imports`, `mode = "strict"` |
| [E015](#e015-forbidden-inline-directive) | Forbidden inline directive | `inline_directives = "warn"` / `"deny"` / `"forbid"`, `mode = "strict"` |
| [E016](#e016-invalid-schema-entry) | Invalid schema entry | always (for packages with schema entries), and `-check-schema` |

No code is reported for a package whose effective policy is `mode = "disabled"`.

---

## E001 — Use after move

**Trigger:** an owned value is read, borrowed, mutated, captured, or returned after it was moved. A value counts as moved once it is passed to a `move` parameter, consumed by a `move` method such as `Close`, or assigned to another owner. If only some paths reach the use, the value is *maybe moved*, and the use is still an error.

```go linenums="1"
package e001

import "github.com/uhvesta/go-borrow/own"

func Consume(o own.Own[[]byte]) {}

func UseAfterMove() {
	buf := own.New([]byte("hello"))
	Consume(buf)
	_ = buf.Borrow()
}
```

```
e001/e001.go:10:6: error[E001]: cannot borrow moved value "buf"
  note: e001/e001.go:9:10: value Consume() here
```

The same check covers a resource used after it is closed:

```
v1/v1.go:15:9: error[E001]: use of moved value "f"
  note: v1/v1.go:14:2: value Close() here
```

The message names the failed operation:

- `use of moved value`
- `cannot borrow moved value`
- `cannot mutate moved value`
- `cannot reborrow moved value`
- `cannot capture moved value … in goroutine`
- `cannot return moved value`

E001 also covers deferred drops:

- `cannot move "x": a deferred drop will close it on function exit`
- `use of moved value "x" in deferred drop`
- `cannot return "x" because a deferred drop will close it before returning to caller`

**Fix:** use the value before moving it, borrow it instead of moving it (`Inspect(buf.Borrow())`), or `Clone()` it when the type supports cloning.

## E002 — Double move

**Trigger:** a value that has already been moved or dropped is moved or dropped again.

```go linenums="1"
package e002

import "github.com/uhvesta/go-borrow/own"

func Consume(o own.Own[[]byte]) {}

func DoubleMove() {
	buf := own.New([]byte("hello"))
	Consume(buf)
	Consume(buf)
}
```

```
e002/e002.go:10:10: error[E002]: cannot move "buf": value was already Consume()
  note: e002/e002.go:9:10: value Consume() here
```

Other forms of E002:

- `cannot drop "f": value was already …`: a second `Close()`.
- `cannot drop "f": a deferred drop is already scheduled`: an explicit `Close()` after `defer f.Close()`.
- `cannot return "x" more than once`.

```
v1/v1.go:53:2: error[E002]: cannot drop "f": a deferred drop is already scheduled
```

!!! note "Rollback / Commit"
    `defer tx.Rollback()` followed by `tx.Commit()` is a recognized idiom. Once the transaction has committed, the rollback does nothing, so go-borrow does not report it.

**Fix:** move each owned value exactly once. When ownership must reach two places, pass a borrow to one of them, or `Clone()`.

## E003 — Borrow conflict

**Trigger:** a new borrow overlaps a live borrow of the same place, and the two are incompatible: two mutable borrows, or one mutable and one shared. Borrows are *non-lexical*. A borrow stays live until its last use, not until the end of its scope.

```go linenums="1"
package e003

import "github.com/uhvesta/go-borrow/own"

type Config struct{ Port int }

func Conflict() {
	cfg := own.New(Config{Port: 8080})
	r := cfg.Borrow()
	m := cfg.BorrowMut()
	m.Set(Config{Port: 9090})
	_ = r.Deref()
}
```

```
e003/e003.go:10:7: error[E003]: cannot borrow "cfg" as mutable because it is also borrowed as immutable
  note: e003/e003.go:9:7: immutable borrow created here
  note: e003/e003.go:12:6: borrow later used here
```

The three variants are:

- `cannot borrow "x" as mutable more than once at a time`
- `cannot borrow "x" as mutable because it is also borrowed as immutable`
- `cannot borrow "x" as immutable because it is also borrowed as mutable`

Borrows of different fields (`a.X` and `a.Y`) do not conflict. Index projections (`a[i]` and `a[j]`) are treated as possibly overlapping, so they do conflict.

**Fix:** finish using the first borrow before creating the second. The reordered code below passes:

```go
cfg := own.New(Config{Port: 8080})
r := cfg.Borrow()
_ = r.Deref()        // last use of r: the shared borrow ends here
m := cfg.BorrowMut() // ok
m.Set(Config{Port: 9090})
```

## E004 — Mutate while borrowed

**Trigger:** the owner is written or reassigned while a borrow of it is live, or something is written through a read-only `own.Ref` or `own.Shared`.

```go linenums="1"
package e004

import "github.com/uhvesta/go-borrow/own"

type Config struct{ Port int }

func MutateWhileBorrowed() {
	cfg := own.New(Config{Port: 8080})
	r := cfg.Borrow()
	cfg.Set(Config{Port: 9090})
	_ = r.Deref()
}
```

```
e004/e004.go:10:2: error[E004]: cannot mutate "cfg" while it is borrowed
  note: e004/e004.go:9:7: immutable borrow created here
  note: e004/e004.go:11:6: borrow later used here
```

Other forms of E004:

- `cannot assign to "x" while it is borrowed`
- `cannot mutate through read-only shared reference "r"`: for example, a write to a field through the `*T` handed to an `own.With` callback, or a call to a mutating method through a `Ref`.
- `cannot mutably reborrow read-only shared reference`

**Fix:** mutate before borrowing or after the borrow's last use. To mutate through a handle, take `BorrowMut()` and use `own.WithMut`, not a `Ref`.

## E005 — Read while mutably borrowed

**Trigger:** the owner is read directly while a mutable borrow of it is live.

```go linenums="1"
package e005

import "github.com/uhvesta/go-borrow/own"

type Config struct{ Port int }

func ReadWhileMut() {
	cfg := own.New(Config{Port: 8080})
	m := cfg.BorrowMut()
	_ = cfg.Get()
	m.Set(Config{Port: 9090})
}
```

```
e005/e005.go:10:6: error[E005]: cannot read "cfg" while it is mutably borrowed
  note: e005/e005.go:9:7: mutable borrow created here
  note: e005/e005.go:11:2: borrow later used here
```

**Fix:** read through the mutable borrow (`m.Get()`), or read the owner after the borrow's last use.

## E006 — Move while borrowed

**Trigger:** an owned value is moved, dropped, or moved into a goroutine while a borrow of it is live.

```go linenums="1"
package e006

import "github.com/uhvesta/go-borrow/own"

func Consume(o own.Own[string]) {}

func MoveWhileBorrowed() {
	s := own.New("hello")
	r := s.Borrow()
	Consume(s)
	_ = r.Deref()
}
```

```
e006/e006.go:10:10: error[E006]: cannot move "s" while it is borrowed
  note: e006/e006.go:9:7: immutable borrow created here
  note: e006/e006.go:11:6: borrow later used here
```

The variants are `cannot drop "x" while it is borrowed` and `cannot move "x" into goroutine while it is borrowed`.

**Fix:** end every borrow before moving or closing the owner.

## E007 — Dangling borrow

**Trigger:** a borrow outlives the value it points into. The cases are:

- returning a borrow of a local variable;
- returning a borrow of a parameter that the function received by value (`move`);
- returning a borrow from a different parameter than its declared `borrows_from` origin;
- storing a borrow in a package-level variable.

```go linenums="1"
package e007

import "github.com/uhvesta/go-borrow/own"

func Dangling() own.Ref[string] {
	s := own.New("hello")
	return s.Borrow()
}
```

```
e007/e007.go:7:2: error[E007]: cannot return borrow of local variable "s"
  note: e007/e007.go:7:9: borrow created here
```

A declared origin is enforced as well:

```go
//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] {
	return b
}
```

```
v1/v1.go:20:2: error[E007]: returned borrow originates from parameter "b", violating declared borrows_from origin "a"
```

A borrow stored in a package global is also reported:

```
v1/v1.go:38:2: error[E007]: cannot escape borrowed reference "$t1" into package global
```

`$tN` names a compiler temporary. Here it is the result of `s.Borrow()`.

**Fix:** return the owner (`own.Own[T]`) instead of a borrow, borrow from a parameter the caller owns, or correct the `borrows_from` annotation.

## E008 — Must-drop leak

**Trigger:** with strict drops enabled, an owned `must_drop` resource is not closed, dropped, moved, or returned on some exit path. It is also reported when the resource is overwritten while it still holds an open resource. Examples of `must_drop` types are `*os.File`, `*sql.Rows`, and any type annotated `must_drop`.

```go linenums="1"
package e008

import "os"

func Leak(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_, err = f.Stat()
	return err
}
```

```
$ go-borrow -strict-drops ./e008
e008/e008.go:6:2: error[E008]: owned resource "f" must be closed, dropped, moved, or returned on every exit path
```

The leak is reported where the local is declared. The `err != nil` path is not a leak: when the constructor returns an error, the resource is treated as never acquired.

Overwriting an open resource is also E008:

```
v1/v1.go:43:9: error[E008]: cannot overwrite unclosed resource "f" before closing, dropping, moving, or returning it
```

**Fix:** `defer f.Close()` right after the error check, or pass ownership on by moving or returning the value.

**Enabled by:** the `-strict-drops` CLI flag, a policy with `strict_drops = true`, or `mode = "strict"`.

## E009 — Goroutine borrow escape

**Trigger:** a borrow, or an owned value that is still in use, crosses into concurrent code. The cases are:

- a goroutine captures a borrow;
- a borrow is sent over a channel;
- a borrow is passed to a parameter declared `escapes = true` in a schema;
- an owned value is captured by a goroutine and then used again by the spawning function;
- a goroutine captures a value whose deferred drop will close it when the function returns.

```go linenums="1"
package e009

import "github.com/uhvesta/go-borrow/own"

func Spawn() {
	s := own.New("hello")
	r := s.Borrow()
	go func() {
		_ = r.Deref()
	}()
}
```

```
e009/e009.go:8:2: error[E009]: cannot capture borrowed reference "r" in goroutine
```

Other forms:

```
v1/v1.go:25:2: error[E009]: cannot send borrowed reference "$t1" over channel
v1/v1.go:30:2: error[E009]: cannot share owned value "s" across goroutines; still used after spawn
  note: v1/v1.go:31:6: value later used here
```

The remaining variants are `cannot pass borrowed reference "x" to escaping parameter of F` and `cannot capture "x" in goroutine while a deferred drop will close it on return`.

**Fix:** move ownership into the goroutine and stop using the value afterwards. Or use `own.Shared[T]` and give the goroutine its own `Clone()`:

```go
s := own.NewShared("hello")
c := s.Clone()
go func() { _ = c.Deref() }()
```

## E010 — Shallow-copy alias

**Trigger:** a value whose type is not copyable is copied out of an owner, for example with `Get()` or `Deref()`. A type is not copyable when it holds slices, maps, pointers or other reference fields. A copy would share backing storage with the owner.

```go linenums="1"
package e010

import "github.com/uhvesta/go-borrow/own"

type Buffer struct{ Data []byte }

func Alias() []byte {
	b := own.New(Buffer{Data: []byte("abc")})
	v := b.Get()
	return v.Data
}
```

```
e010/e010.go:9:7: error[E010]: cannot shallow-copy non-copyable inner type "example.com/app/e010.Buffer" from "b"; use own.With / own.WithMut or borrow a field instead
```

**Fix:** inspect the value inside a scoped callback, or borrow the specific field:

```go
n := own.With(b.Borrow(), func(v *Buffer) int { return len(v.Data) })

p := own.BorrowField(cfg.Borrow(), func(c *Config) *int { return &c.Port })
```

## E011 — Raw-pointer escape

**Trigger:** a raw `*T` obtained from a mutable borrow (`m.Ptr()`), or the pointer an `own.With` / `own.WithMut` callback receives, escapes its scope. For example, it is stored in a package variable or captured by a goroutine.

```go linenums="1"
package e011

import "github.com/uhvesta/go-borrow/own"

type Config struct{ Port int }

var leaked *Config

func Escape() {
	cfg := own.New(Config{Port: 8080})
	m := cfg.BorrowMut()
	leaked = m.Ptr()
}
```

```
e011/e011.go:12:11: error[E011]: cannot escape raw pointer from "m"; mutate fields in-place or use own.WithMut
```

**Fix:** mutate in place (`m.Ptr().Port = 9090`) or use `own.WithMutDo(cfg.BorrowMut(), func(c *Config) { c.Port = 9090 })`. Under `forbid_raw_pointers`, every form of `Mut.Ptr` is also reported as E013, so prefer `own.WithMut`.

## E012 — Forbidden unsafe or reflect

**Trigger:** the package imports `unsafe` while `forbid_unsafe` is in effect, or imports `reflect` while `forbid_reflect` is in effect. The diagnostic is placed on the import spec.

```go linenums="1"
package e012

import "unsafe"

func Size() uintptr {
	var x int64
	return unsafe.Sizeof(x)
}
```

```toml
[[policies]]
paths = ["example.com/app/e012"]
forbid_unsafe = true
```

```
e012/e012.go:3:8: error[E012]: importing "unsafe" is forbidden by policy for package "example.com/app/e012"
```

**Fix:** move the code that needs `unsafe` into a small package that a separate policy allows or disables.

**Enabled by:** `forbid_unsafe` (on in `mode = "strict"`) and `forbid_reflect` (off unless set explicitly, even in strict mode).

## E013 — Forbidden raw pointer

**Trigger:** raw pointer usage while `forbid_raw_pointers` is in effect. The checked forms are:

- `*T` types in signatures, fields, package variables, aliases, and defined pointer types, where `T` is neither an `own` type nor a schema-annotated type;
- dereferencing such a pointer;
- `&x` of such a value, and `new(T)`;
- calls that return raw pointers;
- `own.Mut.Ptr`, whether called directly, used as a method value, or used as a method expression.

```go linenums="1"
package e013

type Node struct{ Val int }

func Bump(n *Node) {
	n.Val++
}
```

```toml
[[policies]]
paths = ["example.com/app/e013"]
forbid_raw_pointers = true
```

```
e013/e013.go:5:13: error[E013]: raw pointer type "*example.com/app/e013.Node" is forbidden by strict policy; use own.Own/Ref/Mut/Shared or a schema-annotated type
```

These uses are exempt:

- the `*T` parameter of an `own.With` / `WithMut` / `WithMutDo` callback, and dereferences of it;
- the parameter and result types of `BorrowField` / `BorrowFieldMut` projections;
- `&param.Field` chains in return statements.

Pointers to schema-annotated types, such as `*os.File` or `*sql.DB`, are allowed.

**Fix:** take `own.Mut[Node]` and mutate it through `own.WithMutDo`, or annotate `Node` in a schema. Packages that need `&dest` arguments (for example `Rows.Scan`) can set `forbid_raw_pointers = false`.

## E014 — Unannotated import

**Trigger:** while `forbid_unannotated_imports` is in effect, the package imports something that has no ownership schema, is not in the same Go module, and does not match `allow_unannotated_imports`.

```go linenums="1"
package e014

import "container/list"

func New() int {
	return list.New().Len()
}
```

```toml
[[policies]]
paths = ["example.com/app/e014"]
forbid_unannotated_imports = true
```

```
e014/e014.go:3:8: error[E014]: import "container/list" has no ownership schema; add a .borrow.toml/.borrow.yaml entry or allow_unannotated_imports exemption
```

Standard-library packages are checked too. Only packages covered by the embedded baseline count as annotated. Run `go-borrow -schema-coverage` to see which external symbols the code calls and which have contracts:

```
Schema coverage: 2/4 external symbols contracted (2/4 calls), 2 inferred symbols (2 calls)
  [inferred] container/list.(*List).Len (method, 1 call(s))
  [inferred] container/list.New (func, 1 call(s))
  [contract] os.(*File).Stat (method, 1 call(s))
  [contract] os.Open (func, 1 call(s))
```

**Fix:** add a schema entry for the package (see [Schemas](schemas.md)), or allowlist it with `allow_unannotated_imports = ["container/list"]`.

## E015 — Forbidden inline directive

**Trigger:** a `//borrow:` directive appears in a package whose `inline_directives` level is `warn`, `deny` or `forbid`, and no allow or expect pattern matches it. A stale `expect_inline_directives` entry is also reported as E015, at warning severity. See [Inline directives](inline-directives.md) and [Policies](policies.md#inline-directive-levels).

```go linenums="1"
package e015

import "github.com/uhvesta/go-borrow/own"

//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] {
	return a
}

//borrow:owned must_drop drop=Close
type Handle struct{ fd int }

func (h *Handle) Close() {}
```

```toml
[[policies]]
paths = ["example.com/app/e015"]
mode = "strict"                      # inline_directives = "deny"
expect_inline_directives = ["Gone"]
```

```
e015/e015.go:5:1: error[E015]: inline //borrow: directive on func "PickFirst" is denied by policy for package "example.com/app/e015"; move the contract to a workspace .borrow schema or allowlist "PickFirst" in [[policies]]
e015/e015.go:10:1: error[E015]: inline //borrow: directive on type "Handle" is denied by policy for package "example.com/app/e015"; move the contract to a workspace .borrow schema or allowlist "Handle" in [[policies]]
e015/e015.go:1:1: warning[E015]: unfulfilled expect_inline_directives entry "Gone" in package "example.com/app/e015"; remove the stale expectation or restore the //borrow: directive
```

`allow_inline_directives = ["lifetime"]` would accept `PickFirst`, because its directive is a pure lifetime annotation that matches its signature. It would not accept `Handle`, because that directive adds ownership semantics.

Under `forbid`, later rules cannot lift the restriction, and `severity = "warning"` does not soften it:

```
e015/e015.go:5:1: error[E015]: inline //borrow: directive on func "PickFirst" is forbidden by policy for package "example.com/app/e015" (inline_directives = "forbid" cannot be overridden)
```

**Fix:** move the contract into a workspace `.borrow.toml` / `.borrow.yaml` file, or allowlist the symbol (`allow_inline_directives = ["PickFirst"]`). If the symbol must keep a directive, use `expect_inline_directives`. The exemption is then removed when the directive goes away.

## E016 — Invalid schema entry

**Trigger:** a schema entry does not match the Go code it annotates. go-borrow reports:

- a package, function, type, method, or receiver type that cannot be resolved;
- a `drop_method` that does not exist;
- a malformed method key;
- a param or return count that differs from the signature;
- a mismatch in variadic shape;
- an annotation on a Go type alias (annotate the concrete target type instead);
- a consumer schema that tries to override a promoted method locked by its producer.

A normal run checks E016 for every package that is not disabled. go-borrow validates the schemas of the package's imports, reported at the import spec, and the package's own entries, reported at the package clause.

```go linenums="1"
package e016

func Open(name string) (int, error) { return 0, nil }
```

```toml
# .borrow/policy.borrow.toml
[packages."example.com/app/e016".functions.Open]
params = ["copy", "copy"]
returns = ["owned", "copy"]

[packages."example.com/app/e016".functions.Missing]
returns = ["copy"]
```

```
e016/e016.go:1:1: error[E016]: schema for "example.com/app/e016" references unresolved function "Missing"
e016/e016.go:1:1: error[E016]: schema for "example.com/app/e016" function Open declares 2 param(s), but installed signature has 1
```

`go-borrow -check-schema` checks every registry entry against the installed packages, without borrow checking any code. Its findings have no source position, so they print without one:

```
error[E016]: schema for "example.com/app/e016" references unresolved function "Missing"
```

`-check-schema` can also report `schema references unresolved package "…"` when a schema names a package that is not in the build.

**Fix:** update the entry to match the installed signature, or delete it. When a dependency upgrade causes E016, the dependency's API changed and its contract needs review.

## See also

- [Policies](policies.md): enabling E008 and E012–E015.
- [CLI](cli.md): `-json`, `-strict-drops`, `-check-schema`, `-schema-coverage`, `-dump-ir`.
- [Ownership API](ownership-api.md): `own.With`, `BorrowField`, `Shared`, and the other APIs the fixes use.
- [Architecture](architecture.md): which analysis pass reports each code.
