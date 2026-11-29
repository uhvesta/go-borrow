# Examples

This page shows real Go bugs that go-borrow catches statically, including bugs in
**unmodified standard library and third-party code**. It also covers idioms and
workarounds for when the borrow checker pushes back.

Each example names its diagnostic code. See
[Diagnostics](diagnostics.md) for the full list.

!!! note "Snippets are function bodies"
    Unless a snippet shows a full `func`, treat it as a function body in
    a package that imports `github.com/uhvesta/go-borrow/own` and any stdlib
    packages it uses.

## Bugs go-borrow prevents

### `bytes.Buffer.Bytes()` slice corruption

**Diagnostic:** `E004` (mutate while borrowed)

In standard Go, `buf.Bytes()` returns a slice that aliases `buf`'s internal
backing array. Mutating `buf` while you hold that slice silently overwrites or
detaches it. This is a classic production bug.

=== "Rejected"

    ```go
    var buf bytes.Buffer
    buf.WriteString("header:")
    view := buf.Bytes()        // schema: returns ref borrowing from receiver `buf`
    buf.WriteString("payload") // E004: cannot mutate `buf` while borrowed by `view`
    fmt.Println(string(view))  // `view` is still live here
    ```

=== "Accepted"

    ```go
    var buf bytes.Buffer
    buf.WriteString("header:")
    view := buf.Bytes()
    fmt.Println(string(view))  // last use of `view`
    buf.WriteString("payload") // OK
    ```

!!! tip "Non-lexical lifetimes"
    A borrow ends at its **last use**, not at the end of the enclosing block.
    The accepted version passes because `view` is dead before `buf` is
    mutated.

### Use-after-close, double-close, and leaks of stdlib resources

**Diagnostics:** `E001` (use after move), `E002` (double move), `E008` (must-drop leak)

The bundled stdlib schema (`schema/stdlib.borrow.toml`) enforces resource
lifecycles on plain `*os.File`, `net.Conn`, `*sql.Rows`, and similar types. No
wrappers are needed. `(*os.File).Close` consumes its receiver:

```go
f, err := os.Open("data.txt")
if err != nil {
    return err
}
f.Close()   // schema: (*os.File).Close consumes the receiver
f.Read(buf) // E001: use of moved value `f`
f.Close()   // E002: `f` was already closed
```

With `-strict-drops`, go-borrow also reports resources that are never released:

```go
func leak(path string) error {
    f, err := os.Open(path)
    if err != nil {
        return err // OK: the `err != nil` guard marks `f` unacquired on this path
    }
    // Forgot f.Close() or defer f.Close()
    return nil // E008: owned resource "f" must be closed, dropped, moved, or returned
}
```

!!! info
    `E008` is reported only with `-strict-drops` (see [CLI](cli.md)).
    Types opt in with `must_drop = true` in their schema.

### Use-after-move and moving inside a loop

**Diagnostics:** `E001`, `E002`

```go
a := own.New(42)
b := own.Move(a) // ownership moves to `b`
_ = a.Get()      // E001: use of moved value `a`
_ = b.Get()
```

The checker follows loop back-edges. A move that is fine on the first
iteration is caught on the second:

```go
func consume(v own.Own[string]) { /* takes ownership */ }

func send() {
    payload := own.New("secret")
    for i := 0; i < 3; i++ {
        consume(payload) // E002: `payload` was moved on a previous iteration
    }
}
```

### Aliasing XOR mutability

**Diagnostics:** `E003`, `E004`, `E005`, `E006`

You can have many shared borrows or one exclusive borrow, never both at once.
go-borrow tracks this through structs and closures too.

=== "Two mutable borrows"

    ```go
    x := own.New(10)
    m1 := x.BorrowMut()
    m2 := x.BorrowMut() // E003: cannot mutably borrow `x` while mutably borrowed by `m1`
    m1.Set(20)
    m2.Set(30)
    ```

=== "Borrow inside a struct"

    ```go
    type View struct {
        Data own.Ref[int]
    }

    x := own.New(10)
    v := View{Data: x.Borrow()}
    x.Set(99)          // E004: `v` still holds an active borrow of `x`
    _ = v.Data.Deref()
    ```

=== "Borrow captured by a closure"

    ```go
    x := own.New(10)
    r := x.Borrow()
    cb := func() int { return r.Deref() }
    x.Set(99) // E004: `cb` captures `r` and is still live below
    _ = cb()
    ```

### Returning dangling borrows

**Diagnostic:** `E007`

```go
func badRef() own.Ref[int] {
    local := own.New(42)
    return local.Borrow() // E007: cannot return borrow of local variable `local`
}
```

The same check catches a returned struct (`View{Data: local.Borrow()}`) or
closure (`func() int { return r.Deref() }`) that captures a borrow of a local.

### Borrows escaping into goroutines

**Diagnostic:** `E009`

```go
x := own.New(100)
r := x.Borrow()
go func() {
    fmt.Println(r.Deref()) // E009: cannot capture non-Shared borrow `r` in goroutine
}()
```

See [Convert to `own.Shared[T]` before spawning goroutines](#convert-to-ownsharedt-before-spawning-goroutines)
for the fix.

### Shallow-copy aliasing and raw pointer escapes

**Diagnostics:** `E010` (shallow-copy alias), `E011` (raw pointer escape)

Copying a value that contains a slice or map copies only the header, so the
copy silently shares the backing storage. go-borrow blocks that. It also blocks
storing the pointer returned by `Mut.Ptr()`:

=== "Shallow copy"

    ```go
    buf := own.New([]byte("hello"))
    r := buf.Borrow()
    alias := r.Deref() // E010: []byte contains a reference type; the copy would alias the backing array
    _ = alias
    ```

=== "Raw pointer escape"

    ```go
    type Counter struct{ N int }

    box := own.New(Counter{N: 1})
    m := box.BorrowMut()
    raw := m.Ptr() // E011: cannot escape raw *Counter pointer out of `m`
    raw.N = 2
    ```

## Patterns and workarounds

Go wasn't designed around a borrow checker, so you sometimes have to work *with*
go-borrow rather than against it. These are the idioms to use.

### Use scoped callbacks instead of `Deref()` / `Ptr()`

When `T` contains slices, maps, or pointers, `alias := r.Deref()` triggers
`E010`, and `p := m.Ptr()` triggers `E011`. Use an inline projection or a scoped
callback instead: `own.With`, `own.WithMut`, or `own.WithMutDo`.

```go
// Inline projection: allowed, because no alias variable is created.
n := len(buf.Borrow().Deref())

// Scoped read and write: allowed, because the pointer never escapes the closure.
val := own.With(store.Borrow(), func(s *Store) string {
    return s.data["key"]
})
own.WithMutDo(store.BorrowMut(), func(s *Store) {
    s.data["key"] = "new"
})
```

### Clone explicitly to break a borrow

Sometimes a slice from `bytes.Buffer` must outlive the next
`buf.WriteString(...)`. Non-lexical lifetimes can't help, because the backing
array really would be invalidated. Clone the data before mutating:

```go
snapshot := bytes.Clone(buf.Bytes()) // the `buf.Bytes()` borrow ends here
buf.WriteString("more data")         // OK
fmt.Println(string(snapshot))        // independent copy, safe to use
```

For owned values, `own.Clone(r, fn)` creates a new `own.Own[T]` from a borrow.
If `T` holds reference fields, pass a deep-clone function as `fn`.

### Convert to `own.Shared[T]` before spawning goroutines

You can't send an `own.Ref[T]` or `own.Mut[T]` into a `go func()` (`E009`). You
also can't share an `own.Own[T]` that the parent goroutine still uses.

Instead, freeze immutable data into an `own.Shared[T]`, and call `.Clone()` on
the handle for each goroutine, like Rust's `Arc::clone`. The stdlib schema also
marks `sync.Mutex`, `sync.RWMutex`, and `sync.WaitGroup` as shared, so you can
use them.

```go
snap := own.NewShared(data)
var wg sync.WaitGroup
for i := 0; i < 4; i++ {
    wg.Add(1)
    h := snap.Clone()
    go func() {
        defer wg.Done()
        _ = h.Deref()
    }()
}
wg.Wait()
```

### Disambiguate return lifetimes with `//borrow:` directives

Go generics have no lifetime parameters like Rust's `'a` and `'b`. A plain
function such as `func PickFirst(a, b own.Ref[string]) own.Ref[string]` ties its
return value to **both** `a` and `b`. Mutating `b`'s owner while the result is
live therefore produces a false positive.

Add an inline directive above the function to name the parameter the result
borrows from:

```go
//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] {
    return a
}
```

Mutating `b`'s owner while the returned `Ref` is live now passes. Mutating
`a`'s owner is still caught. See [Inline directives](inline-directives.md) for
the full syntax.

### Disjoint struct fields vs. slice elements

- **Struct fields:** mutably borrow disjoint fields (`s.A` and `s.B`) at the
  same time with `own.BorrowFieldMut`.
- **Slice elements:** index projections (`s[0]` and `s[1]`) conservatively
  conflict, as they do in Rust. Workarounds: do the mutation inside a single
  `own.WithMutDo` callback, or split the slice into non-overlapping sub-slices
  (`left, right := s[:mid], s[mid:]`) in a small helper function.

### Annotate third-party code or relax rules with `.borrow/`

A third-party library might ship no schema at all. Add one yourself in
`.borrow/` at your module root (a `.borrow.toml` or `.borrow.yaml` file):

```yaml title=".borrow/thirdparty.borrow.yaml"
version: "1"
packages:
  "example.com/legacy/client":
    types:
      Client:
        mode: owned
        must_drop: true
        drop_methods: [Close]
```

Consumer schemas can only annotate symbols that no producer has annotated.
Contracts from the built-in stdlib schema, inline `//borrow:` directives, and
author-shipped schemas are locked. Redefining one is a load error
(`consumer schema cannot override producer-defined …`), and `-schema` flags
cannot override them either.

To relax a check rather than change a contract, use a path
[policy](policies.md). For example, set `strict_drops = false` or
`severity = "warning"` for the packages that wrap the resource.

See [Schemas](schemas.md#precedence-and-producer-authority) for the precedence
tiers.

### Escape hatch for cyclic graphs, arenas, and low-level code

Some data structures don't fit tree-shaped ownership, such as doubly linked
lists, intrusive caches, and custom allocators. Rust handles these with an
`unsafe` boundary. go-borrow uses the same approach.

Keep cyclic or raw-pointer internals in a small package that uses normal Go
types. Expose an owned/borrowed API from that package, through `own.Own[T]` or a
`.borrow.toml` schema. go-borrow then checks every caller against that boundary.

!!! example "Runnable examples in the repo"
    The [`examples/`](https://github.com/uhvesta/go-borrow/tree/main/examples)
    directory has complete programs: `demo`, `kvstore`, a `webapi` service with
    its own `.borrow/` schemas, and a `thirdparty/pool` package.
