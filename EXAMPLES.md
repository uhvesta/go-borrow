# Examples: Bugs `go-borrow` Prevents & Practical Patterns / Workarounds

This guide shows concrete Go bugs that `go-borrow` catches statically — including on **unmodified Go standard library and third-party code** — followed by the idioms and workarounds ("hacks") you use when the borrow checker pushes back.

---

## Part 1: Real Go Bugs `go-borrow` Prevents

### 1. `bytes.Buffer.Bytes()` Silent Slice Corruption (`E004`)

In standard Go, `buf.Bytes()` returns a slice aliasing `buf`'s internal backing array. Mutating `buf` while holding that slice silently overwrites or detaches it — a classic production bug.

```go
// REJECTED: error[E004] mutate while borrowed
var buf bytes.Buffer
buf.WriteString("header:")
view := buf.Bytes()        // schema: returns ref borrowing from receiver `buf`
buf.WriteString("payload") // E004: cannot mutate `buf` while borrowed by `view`
fmt.Println(string(view))  // `view` is still live here
```

With Non-Lexical Lifetimes (NLL), using `view` *before* mutating `buf` passes cleanly:

```go
// ACCEPTED (NLL releases the borrow after last use of `view`)
var buf bytes.Buffer
buf.WriteString("header:")
view := buf.Bytes()
fmt.Println(string(view))  // last use of `view`
buf.WriteString("payload") // OK!
```

### 2. `*os.File` / `net.Conn` / `*sql.Rows` Use-After-Close, Double-Close & Leaks (`E001`, `E002`, `E008`)

Thanks to `schema/stdlib.borrow.toml`, resource lifecycles are enforced on plain stdlib types with zero wrappers:

```go
// REJECTED: error[E001] use-after-move & error[E002] double-move
f, err := os.Open("data.txt")
if err != nil {
    return err
}
f.Close()        // schema: (*os.File).Close has receiver = "move"
f.Read(buf)      // E001: use of moved value `f`
f.Close()        // E002: cannot drop `f`: value was already closed
```

```go
// REJECTED under -strict-drops: error[E008] must-drop resource leak
func leak(path string) error {
    f, err := os.Open(path)
    if err != nil {
        return err // OK: `err != nil` guard marks `f` unacquired on error path
    }
    // Forgot f.Close() or defer f.Close()!
    return nil // E008: owned resource "f" must be closed, dropped, moved, or returned
}
```

### 3. Use-After-Move & Moving Inside a Loop (`E001`, `E002`)

```go
// REJECTED: error[E001] use-after-move
a := own.New(42)
b := own.Move(a) // ownership moves to `b`
_ = a.Get()      // E001: use of moved value `a`
_ = b.Get()
```

```go
// REJECTED: error[E002] double-move across loop back-edge
payload := own.New("secret")
for i := 0; i < 3; i++ {
    consume(payload) // E002: `payload` is moved on iteration 1, moved again on iteration 2
}
```

### 4. Aliasing XOR Mutability — Direct, Through Structs, and Through Closures (`E003`, `E004`, `E005`, `E006`)

```go
// REJECTED: error[E003] simultaneous mutable borrows
x := own.New(10)
m1 := x.BorrowMut()
m2 := x.BorrowMut() // E003: cannot mutably borrow `x` while mutably borrowed by `m1`
m1.Set(20)
m2.Set(30)
```

```go
// REJECTED: error[E004] borrow hidden inside a struct
type View struct {
    Data own.Ref[int]
}
x := own.New(10)
v := View{Data: x.Borrow()}
x.Set(99)          // E004: `v` still holds an active borrow of `x`
_ = v.Data.Deref()
```

```go
// REJECTED: error[E004] borrow captured by a closure
x := own.New(10)
r := x.Borrow()
cb := func() int { return r.Deref() }
x.Set(99) // E004: `cb` captures `r` and is still live below
_ = cb()
```

### 5. Returning Dangling Borrows (`E007`)

```go
// REJECTED: error[E007] dangling borrow
func badRef() own.Ref[int] {
    local := own.New(42)
    return local.Borrow() // E007: cannot return borrow of local variable `local`
}
```

The same check also catches returning a struct (`View{Data: local.Borrow()}`) or a closure (`func() int { return r.Deref() }`) that captures a local borrow.

### 6. Goroutine Data Races (`E009`)

```go
// REJECTED: error[E009] goroutine borrow escape
x := own.New(100)
r := x.Borrow()
go func() {
    fmt.Println(r.Deref()) // E009: cannot capture non-Shared borrow `r` in goroutine
}()
```

### 7. Shallow-Copy Slice/Map Aliasing (`E010`) & Raw Pointer Escapes (`E011`)

In Go, copying a struct containing a slice or map copies the header and silently aliases the backing storage. `go-borrow` blocks both that and stashing `Mut.Ptr()`:

```go
// REJECTED: error[E010] shallow-copy alias
buf := own.New([]byte("hello"))
r := buf.Borrow()
alias := r.Deref() // E010: []byte contains reference type; shallow copy would alias backing array
_ = alias
```

```go
// REJECTED: error[E011] raw pointer escape
box := own.New(Counter{N: 1})
m := box.BorrowMut()
raw := m.Ptr() // E011: cannot escape raw *Counter pointer out of `m`
raw.N = 2
```

---

## Part 2: Practical Patterns & Workarounds ("Hacks") You Need in Go

Because Go wasn't designed around a borrow checker, you'll occasionally hit patterns where you have to work *with* `go-borrow`. Here are the real idioms and workarounds:

### 1. Use `own.With` / `own.WithMut` / `own.WithMutDo` Instead of `Deref()` / `Ptr()`

When `T` contains slices, maps, or pointers, `alias := r.Deref()` triggers `E010` and `p := m.Ptr()` triggers `E011`.

- **Hack / Idiom**: Use scoped callbacks or direct inline projections:
  ```go
  // Direct inline projection (allowed — no alias variable created):
  n := len(buf.Borrow().Deref())

  // Scoped read/write (allowed — pointer never escapes the closure):
  val := own.With(store.Borrow(), func(s *Store) string {
      return s.data["key"]
  })
  own.WithMutDo(store.BorrowMut(), func(s *Store) {
      s.data["key"] = "new"
  })
  ```

### 2. Clone Explicitly to Break a Borrow (e.g., `bytes.Clone` or `own.Clone`)

If you genuinely need a slice from `bytes.Buffer` to outlive the next `buf.WriteString(...)`, NLL can't save you because the backing array really *would* be invalidated.

- **Hack / Idiom**: Clone the data before mutating:
  ```go
  snapshot := bytes.Clone(buf.Bytes()) // `buf.Bytes()` borrow ends immediately here
  buf.WriteString("more data")         // OK!
  fmt.Println(string(snapshot))        // Safe independent copy
  ```

### 3. Convert to `own.Shared[T]` Before Spawning Goroutines

You can't send `own.Ref[T]` or `own.Mut[T]` into a `go func()` (`E009`), nor share an `own.Own[T]` that the parent goroutine still uses.

- **Hack / Idiom**: Freeze immutable data into `own.Shared[T]` and `.Clone()` the handle for each goroutine (just like Rust's `Arc::clone`), or use `sync.Mutex` / `sync.WaitGroup` (tagged `mode = "shared"` in `stdlib.borrow.toml`):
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

### 4. Disambiguate Multi-Ref Return Lifetimes with `//borrow:` Directives

Go generics don't have Rust lifetime parameters (`'a`, `'b`), so a plain function `func PickFirst(a, b own.Ref[string]) own.Ref[string]` conservatively ties its return value to **both** `a` and `b`. That means mutating `b`'s owner while the return value is live would falsely error!

- **Hack / Idiom**: Add a 1-line inline `//borrow:` directive right above the function:
  ```go
  //borrow:params=ref,ref returns=ref:param:0
  func PickFirst(a, b own.Ref[string]) own.Ref[string] {
      return a
  }
  ```
  Now mutating `b`'s owner while the returned `Ref` is still live passes cleanly, while mutating `a`'s owner is still caught!

### 5. Split Disjoint Struct Borrows vs Slice Indexing

- **Struct fields**: Disjoint fields (`s.A` and `s.B`) can be borrowed mutably at the same time via `own.BorrowFieldMut`.
- **Slice elements (`s[0]` vs `s[1]`)**: Index projections conservatively conflict (just like Rust).
  - **Hack / Idiom**: Mutate inside a single `own.WithMutDo` block, or split into two non-overlapping sub-slices (`left, right := s[:mid], s[mid:]`) inside a small helper function.

### 6. Override or Relax Over-Strict Third-Party Rules via `.borrow/`

Suppose a library author shipped `pool.borrow.toml` marking `Conn` as `must_drop = true`, or an unannotated third-party library isn't checked at all.

- **Hack / Idiom**: Drop a consumer override file in `.borrow/overrides.borrow.yaml` (or `.borrow.toml`). Consumer workspace schemas have higher precedence than author schemas (tier 4 > tier 3), and `-schema` CLI flags override everything (tier 5):
  ```yaml
  version: "1"
  packages:
    "github.com/uhvesta/go-borrow/examples/thirdparty/pool":
      types:
        Conn:
          mode: owned
          must_drop: false # relax E008 in this workspace if managed by a wrapper
  ```

### 7. Escape Hatch for Cyclic Graphs / Arenas / Low-Level Runtime Code

Just like Rust's `unsafe` boundary, some data structures (doubly-linked lists, intrusive caches, custom allocators) don't fit tree-shaped ownership.

- **Hack / Idiom**: Keep the cyclic / raw-pointer internals inside a small dedicated Go package using normal Go types, expose a clean owned/borrowed API (via `own.Own[T]` or a `.borrow.toml` schema), and check all callers against that boundary.
