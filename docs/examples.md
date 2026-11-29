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

### Reusing `bytes.Buffer` across batch frames (`buf.Bytes()` aliasing)

**Diagnostics:** `E004` (mutate while borrowed), `E007` (dangling return)

Reusing one `bytes.Buffer` in a loop to serialize a batch of messages is a
common optimization—and a classic production bug. `buf.Bytes()` aliases `buf`'s
backing array, so storing `buf.Bytes()` in `frames` means the next iteration's
`buf.Reset()` silently overwrites all previously appended frames.

=== "Rejected"

    ```go
    func encodeBatch(records []Record) [][]byte {
        var buf bytes.Buffer
        frames := make([][]byte, 0, len(records))
        for _, rec := range records {
            buf.Reset()                          // E004: `frames` holds a live borrow of `buf`
            _ = json.NewEncoder(&buf).Encode(rec)
            frames = append(frames, buf.Bytes()) // aliases `buf`'s backing array
        }
        return frames // E007: cannot return borrow of local variable `buf`
    }
    ```

=== "Revised (keep all frames)"

    ```go
    func encodeBatch(records []Record) [][]byte {
        var buf bytes.Buffer
        frames := make([][]byte, 0, len(records))
        for _, rec := range records {
            buf.Reset()
            _ = json.NewEncoder(&buf).Encode(rec)
            // Clone detaches the slice from `buf`, ending the borrow before the next Reset.
            frames = append(frames, bytes.Clone(buf.Bytes()))
        }
        return frames
    }
    ```

=== "Revised (stream without cloning)"

    ```go
    func streamBatch(w io.Writer, records []Record) error {
        var buf bytes.Buffer
        for _, rec := range records {
            buf.Reset() // OK: `frame` from the previous iteration is no longer live
            _ = json.NewEncoder(&buf).Encode(rec)
            frame := buf.Bytes()
            if _, err := w.Write(frame); err != nil {
                return err
            }
            // Last use of `frame` was w.Write above; NLL ends the borrow here.
        }
        return nil
    }
    ```

!!! tip "Non-lexical lifetimes"
    A borrow ends at its **last use**, not at the end of the enclosing block.
    `streamBatch` needs zero copies because `frame` is dead before the next
    `buf.Reset()`.

### File/wrapper lifetime bugs (`os.File`, `bufio.Reader`, early-return leaks)

**Diagnostics:** `E001` (use after move), `E006` (drop while borrowed), `E008` (must-drop leak)

The bundled stdlib schema (`schema/stdlib.borrow.toml`) enforces resource
lifecycles on plain `*os.File`, `*bufio.Reader`, `net.Conn`, `*sql.Rows`, and
similar types without any wrappers.

=== "Rejected (leak on error path)"

    ```go
    func writeReport(path string, data []byte) error {
        f, err := os.Create(path)
        if err != nil {
            return err
        }
        if _, err := f.Write(data); err != nil {
            return err // E008: leaks `f` when Write fails
        }
        return f.Close()
    }
    ```

=== "Rejected (closing file while bufio.Reader still uses it)"

    ```go
    func readFirstLine(path string) (string, error) {
        f, err := os.Open(path)
        if err != nil {
            return "", err
        }
        r := bufio.NewReader(f) // schema: owned reader borrowing from `f`
        _ = f.Close()           // E006: cannot drop `f` while borrowed by `r`
        return r.ReadString('\n')
    }
    ```

=== "Revised"

    ```go
    func readFirstLine(path string) (string, error) {
        f, err := os.Open(path)
        if err != nil {
            return "", err
        }
        defer f.Close() // runs after ReadString returns, and covers every error path

        r := bufio.NewReader(f)
        return r.ReadString('\n')
    }
    ```

!!! info
    `E008` is reported with `-strict-drops` (or `mode = "strict"` in `.borrow/`).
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

### Concurrent data races and borrows escaping into goroutines

**Diagnostic:** `E009`

go-borrow rejects both stack borrows captured in goroutines and unsynchronized
mutations of raw pointers, slices, or maps shared across goroutines:

=== "Rejected (data race on raw pointer)"

    ```go
    type Stats struct{ Hits int }

    stats := &Stats{}
    var wg sync.WaitGroup
    for i := 0; i < 4; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            stats.Hits++ // E009: unowned pointer `stats` mutated across goroutines
        }()
    }
    wg.Wait()
    ```

=== "Rejected (stack borrow in goroutine)"

    ```go
    cfg := own.New(Config{Port: 8080})
    r := cfg.Borrow()
    go func() {
        fmt.Println(r.Deref().Port) // E009: cannot capture non-Shared borrow `r` in goroutine
    }()
    ```

=== "Revised (mutable: own.Mutex)"

    ```go
    stats := own.NewMutex(Stats{})
    var wg sync.WaitGroup
    for i := 0; i < 4; i++ {
        h := stats.Clone()
        wg.Add(1)
        go func() {
            defer wg.Done()
            h.WithLock(func(g own.Mut[Stats]) {
                own.WithMutDo(g, func(s *Stats) { s.Hits++ })
            })
        }()
    }
    wg.Wait()
    ```

=== "Revised (read-only: own.Shared)"

    ```go
    cfg := own.NewShared(Config{Port: 8080})
    h := cfg.Clone()
    go func() {
        fmt.Println(h.Deref().Port)
    }()
    ```

### Shallow-copy aliasing and raw pointer escapes

**Diagnostics:** `E010` (shallow-copy alias), `E011` (raw pointer escape)

Copying a slice or map out of an `own.Ref`/`own.Shared` copies only the header,
creating an untracked writable alias to the backing array. Storing a raw pointer
from `Mut.Ptr()` or a `WithLock` guard lets code bypass the borrow or lock scope:

=== "Rejected"

    ```go
    // Storing a slice header out of a read-only Shared handle:
    sh := own.NewShared([]byte("hello"))
    alias := sh.Deref() // E010: shallow-copy of []byte aliases backing array
    alias[0] = 'X'

    // Escaping a Mutex guard past Unlock:
    var leaked own.Mut[int]
    mu.WithLock(func(g own.Mut[int]) {
        leaked = g // E011: guard cannot escape WithLock callback
    })
    leaked.Set(99)
    ```

=== "Revised"

    ```go
    // Read inside a scoped callback (or clone explicitly if you need an owned copy):
    first := own.With(buf.Borrow(), func(b *[]byte) byte {
        return (*b)[0]
    })

    // Perform the mutation inside the lock scope:
    mu.WithLock(func(g own.Mut[int]) {
        g.Set(99)
    })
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

When a slice from `bytes.Buffer` must outlive the next `buf.Reset()` or write
(for example, collecting serialized frames across a loop), non-lexical lifetimes
can't help because the backing array really would be overwritten. Clone the
slice before mutating:

```go
frames = append(frames, bytes.Clone(buf.Bytes())) // borrow ends here
buf.Reset()                                       // OK: frames owns its bytes
```

For owned values, `own.Clone(r, fn)` creates a new `own.Own[T]` from a borrow.
If `T` holds reference fields, pass a deep-clone function as `fn`.

### Share across goroutines with `own.Shared[T]` or `own.Mutex[T]`

You can't send an `own.Ref[T]` or `own.Mut[T]` into a `go func()` (`E009`), nor
mutate an unowned pointer/slice/map concurrently across goroutines.

- For **read-only** data, freeze it in `own.NewShared(data)` and call `.Clone()`
  per goroutine (like Rust's `Arc<T>`).
- For **mutable** data, wrap it in `own.NewMutex(state)` or
  `own.NewRWMutex(state)` and mutate inside `WithLock` / read inside `WithRLock`
  (like Rust's `Arc<Mutex<T>>` / `Arc<RwLock<T>>`).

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
