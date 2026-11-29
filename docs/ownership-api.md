# Ownership API

The `own` package (`github.com/uhvesta/go-borrow/own`) provides generic handles for ownership, borrowing, and thread-safe sharing in ordinary Go code:

| Handle | Role | Rust analogy |
| :--- | :--- | :--- |
| `own.Own[T]` | The single owner of a value | `T` / `Box<T>` |
| `own.Ref[T]` | A shared, immutable borrow | `&T` |
| `own.Mut[T]` | An exclusive, mutable borrow | `&mut T` |
| `own.Shared[T]` | An immutable handle safe to read from many goroutines | `Arc<T>` (immutable) |
| `own.Mutex[T]` | A data-owning exclusive lock handle safe to mutate across goroutines | `Arc<Mutex<T>>` |
| `own.RWMutex[T]` | A data-owning reader-writer lock handle safe across goroutines | `Arc<RwLock<T>>` |

The package is plain Go with no dependencies. Each handle is a struct holding one value or one pointer, and each method is a one-line accessor, so the runtime cost is close to zero. **The runtime enforces nothing.** `go-borrow` enforces the rules on this page at compile time. It recognizes each constructor and method call when it lowers your code to its CFG IR (see [Architecture](architecture.md)).

```go
import "github.com/uhvesta/go-borrow/own"
```

!!! tip "You don't need `own` to get checking"
    Standard library and third-party types are checked through [schemas](schemas.md) with no wrapping. For example, `*os.File` is already a move-only, must-close resource. Use `own` for your *own* values when you want borrow rules on data with no natural owner type.

---

## Concepts

### Owner

An `Own[T]` has exactly one live binding. Assigning, passing by value, returning, capturing in a goroutine, or calling `own.Move` **moves** it. After a move, the source binding is dead:

- using it reports **E001** (use after move)
- moving it again reports **E002** (double move)

The checker tracks moves across branches and loop back-edges, so a move inside a loop body is caught on the second iteration. A struct with an `Own[T]` field is owned too, so copying the struct moves it.

### Shared borrow

`Ref[T]` is a read-only view of an owner. A `Ref` can be copied freely, and any number can coexist. While a shared borrow is live:

- the owner can still be read
- the owner cannot be written (**E004**), mutably borrowed (**E003**), or moved/dropped (**E006**)

### Mutable borrow

`Mut[T]` is the only access path to the owner while it is live. No other borrow may coexist with it (**E003**). The owner cannot be read (**E005**), written (**E004**), or moved (**E006**) until the `Mut` dies.

A `Mut` is move-only. `m2 := m` moves `m`, so two copies of one exclusive borrow cannot exist.

### Shared and synchronized handles

- `Shared[T]` holds a frozen immutable value that any number of goroutines can read concurrently without locks.
- `Mutex[T]` and `RWMutex[T]` own mutable state behind a `sync.Mutex` / `sync.RWMutex` and only expose a scoped `Mut[T]` / `Ref[T]` guard inside `WithLock` / `WithRLock` callbacks. Because the guard cannot escape the callback (**E011**), data cannot be accessed without holding the lock.

Capturing a bare `Ref`, `Mut`, reused `Own`, or unowned pointer/slice/map mutated across goroutines reports **E009**.

### Non-Lexical Lifetimes (NLL)

A borrow lives from its creation to its **last use**, not to the end of the enclosing block. A backward liveness pass computes the last use at each program point, so this code is accepted:

```go
cfg := own.New(Config{Host: "localhost", Port: 8080})

r := cfg.Borrow()
fmt.Println(r.Deref().Host) // last use of r: the shared loan ends here

m := cfg.BorrowMut() // OK: no live shared loan remains
m.Ptr().Port = 9090
```

Borrows stored in structs, captured by closures, or returned from calls stay live as long as their container is live.

---

## API reference

Each entry gives the signature, the runtime behavior, and **what the checker does with the call**.

### `Own[T]`

```go
type Own[T any] struct{ /* val T */ }
```

| Signature | Runtime behavior | Checker semantics |
| :--- | :--- | :--- |
| `func New[T any](v T) Own[T]` | Wraps `v`. | Creates a new owner. If `v` is itself an owned binding, it is **moved** into the new handle. |
| `func (o *Own[T]) Borrow() Ref[T]` | Returns `Ref{&o.val}`. | Opens a **shared loan** on `o`. Conflicts with any live `Mut` (E003). |
| `func (o *Own[T]) BorrowMut() Mut[T]` | Returns `Mut{&o.val}`. | Opens an **exclusive loan** on `o`. Conflicts with any other live loan (E003). |
| `func (o *Own[T]) Get() T` | Returns a copy of the value. | A **read** of `o`: E005 while a `Mut` is live, E001 after a move. Storing or returning the result when `T` contains slices, maps, pointers, channels, funcs, or interfaces reports **E010**. |
| `func (o *Own[T]) Set(v T)` | Overwrites the value. | A **write** of `o`: E004 while any loan is live. An owned `v` is moved in. |
| `func (o *Own[T]) Replace(v T) T` | Swaps in `v` and returns the old value. | A **write** of `o`, like `Set`. The result is a fresh value. |
| `func (o *Own[T]) IntoInner() T` | Returns the value and zeroes the slot. | **Moves** `o`. Later use is E001, and calling it while borrowed is E006. |
| `func (o *Own[T]) Drop()` | Resets the slot to the zero value. | An explicit **drop** of `o`. Dropping twice is E002, and dropping while borrowed is E006. |
| `func Move[T any](o Own[T]) Own[T]` | Returns `o`. | **Moves** the argument. `b := own.Move(a)` makes `b` the owner and kills `a`. |
| `func Clone[T any](r Ref[T], fn func(T) T) Own[T]` | Builds a new owner from `*r.ptr`, through `fn` if it is non-nil. | **Reads** through `r` and creates an owner that does not depend on the borrow. Passing `nil` for `fn` when `T` contains reference types reports **E010**, because the "clone" would alias the borrowed storage. Pass a deep-copy function instead. |

### `Ref[T]`

```go
type Ref[T any] struct{ /* ptr *T */ }
```

| Signature | Runtime behavior | Checker semantics |
| :--- | :--- | :--- |
| `func (r Ref[T]) Deref() T` | Returns `*r.ptr`. | A read through the borrow. Storing or returning the copy when `T` contains reference types reports **E010**. An inline projection such as `len(r.Deref().items)` is fine. |
| `func (r Ref[T]) Reborrow() Ref[T]` | Returns a `Ref` with the same pointer. | A shared reborrow. The new `Ref` keeps the original loan alive. |
| `func BorrowField[T any, F any](r Ref[T], proj func(*T) *F) Ref[F]` | Returns `Ref{proj(r.ptr)}`. | Projects a shared borrow onto one field. See [Field projections](#field-projections). A non-literal `proj` reports **E011**. |
| `func BorrowSlice[T any](r Ref[[]T], low, high int) Ref[[]T]` | Returns `Ref` to `(*r.ptr)[low:high:high]`. | A shared reborrow of the whole source slice. The full slice expression caps capacity at `high`, so `append` on the sub-slice cannot write into the parent's tail. |
| `func With[T any, R any](r Ref[T], fn func(*T) R) R` | Calls `fn(r.ptr)`. | Scoped **read** access to a non-copyable `T`. See [Scoped callbacks](#scoped-callbacks-with-withmut-withmutdo). |

### `Mut[T]`

```go
type Mut[T any] struct{ /* ptr *T */ }
```

| Signature | Runtime behavior | Checker semantics |
| :--- | :--- | :--- |
| `func (m Mut[T]) Deref() T` | Returns `*m.ptr`. | A read through the borrow. Stored or returned reference-bearing copies report **E010**. |
| `func (m Mut[T]) Set(v T)` | Writes `*m.ptr = v`. | A write through the borrow. An owned `v` is moved in. |
| `func (m Mut[T]) Ptr() *T` | Returns `m.ptr`. | A write through the borrow. Inline use (`m.Ptr().Port = 9090`) is allowed. Assigning the pointer to a variable, returning it, storing it, or passing it as an argument reports **E011** (raw pointer escape). |
| `func (m Mut[T]) AsRef() Ref[T]` | Returns `Ref{m.ptr}`. | Downgrades to a shared reborrow that is derived from, and keeps alive, the exclusive loan. |
| `func (m Mut[T]) ReborrowMut() Mut[T]` | Returns a `Mut` with the same pointer. | A nested exclusive reborrow. Use it to lend `m` to a callee without moving `m` itself. |
| `func BorrowFieldMut[T any, F any](m Mut[T], proj func(*T) *F) Mut[F]` | Returns `Mut{proj(m.ptr)}`. | Projects an exclusive borrow onto one field. Disjoint fields can be borrowed mutably at the same time. A non-literal `proj` reports **E011**. |
| `func WithMut[T any, R any](m Mut[T], fn func(*T) R) R` | Calls `fn(m.ptr)`. | Scoped **write** access. A reference-bearing `R` that is stored reports **E010**. |
| `func WithMutDo[T any](m Mut[T], fn func(*T))` | Calls `fn(m.ptr)`. | Scoped **write** access with no result. |

### `Shared[T]`

```go
type Shared[T any] struct{ /* ptr *T */ }
```

| Signature | Runtime behavior | Checker semantics |
| :--- | :--- | :--- |
| `func NewShared[T any](v T) Shared[T]` | Copies `v` to the heap and keeps a pointer. | Freezes `v`. If `v` is an owned binding **or contains reference types** (a slice, map, or pointer), the source is **moved**, so later writes to it report E001. Passing `&x` also moves `x`. |
| `func (s Shared[T]) Clone() Shared[T]` | Returns a handle to the same value. | A read of `s`. Clone one handle per goroutine. |
| `func (s Shared[T]) Deref() T` | Returns `*s.ptr`. | A read. Stored or returned reference-bearing copies report **E010**. Writing through a `Shared` dereference is rejected. |

### `Mutex[T]` and `RWMutex[T]`

```go
type Mutex[T any] struct{ /* inner *mutexInner[T] */ }
type RWMutex[T any] struct{ /* inner *rwMutexInner[T] */ }
```

| Signature | Runtime behavior | Checker semantics |
| :--- | :--- | :--- |
| `func NewMutex[T any](v T) Mutex[T]` | Moves `v` into a heap-allocated `sync.Mutex`-guarded cell. | Takes ownership of `v` (moves owned or reference-bearing sources and invalidates pre-existing aliases, **E001**). Rejects wrapping a stack `Ref`/`Mut` (**E009**). |
| `func (m Mutex[T]) Clone() Mutex[T]` | Returns a handle to the same mutex and value. | `KindShared`: safe to clone per goroutine without **E009**. |
| `func (m Mutex[T]) WithLock(fn func(Mut[T]))` | Locks, runs `fn(Mut[T])`, unlocks in `defer`. | Enforces that the `Mut[T]` guard (and any reborrow or pointer derived from it) cannot escape the callback (**E011**), and rejects re-entrant locking of the same mutex variable (**E003**). |
| `func WithLock[T, R any](m Mutex[T], fn func(Mut[T]) R) R` | Same as `m.WithLock`, returning `R`. | Same guard-escape and deadlock checks; storing a reference-bearing `R` reports **E010**. |
| `func NewRWMutex[T any](v T) RWMutex[T]` | Moves `v` into a `sync.RWMutex`-guarded cell. | Same intake and borrow-escape checks as `NewMutex`. |
| `func (rw RWMutex[T]) Clone() RWMutex[T]` | Returns a handle to the same `RWMutex`. | `KindShared`: safe to share across goroutines. |
| `func (rw RWMutex[T]) WithRLock(fn func(Ref[T]))` | Acquires `RLock`, runs `fn(Ref[T])`, unlocks in `defer`. | Scoped **read-only** guard: mutating through the guard reports **E004**, escaping the guard reports **E011**. |
| `func (rw RWMutex[T]) WithLock(fn func(Mut[T]))` | Acquires exclusive `Lock`, runs `fn(Mut[T])`, unlocks in `defer`. | Same exclusive guard checks as `Mutex.WithLock`. |
| `func WithRLock[T, R any](rw RWMutex[T], fn func(Ref[T]) R) R` | Same as `rw.WithRLock`, returning `R`. | Same read-only guard checks; storing a reference-bearing `R` reports **E010**. |
| `func WithRWLock[T, R any](rw RWMutex[T], fn func(Mut[T]) R) R` | Same as `rw.WithLock`, returning `R`. | Same exclusive guard checks; storing a reference-bearing `R` reports **E010**. |

---

## Idioms

### Scoped callbacks: `With`, `WithMut`, `WithMutDo`

When `T` holds slices, maps, or pointers, `alias := r.Deref()` (E010) and `p := m.Ptr()` (E011) are rejected, because either one lets the data outlive or escape the borrow. Use a callback instead. The `*T` exists only inside the function literal:

```go
// Read: the callback's *Store parameter is read-only.
val := own.With(store.Borrow(), func(s *Store) string {
	return s.data["key"] // returning a string copy is fine
})

// Write: exclusive access for the duration of the callback.
own.WithMutDo(store.BorrowMut(), func(s *Store) {
	s.data["key"] = "new"
})
```

Inside the callback, the checker enforces:

| Inside the callback | Result |
| :--- | :--- |
| Mutating through the `With` parameter (`s.n = 1`, `*s = ...`, or an unannotated pointer-receiver method) | **E004**: the parameter is a shared borrow. |
| Assigning the pointer, or a reference-typed value derived from it, to an outer variable | **E011** |
| Returning a reference-typed value derived from the pointer (for example `return s.items`) | **E011** |
| Passing a reference-typed alias to another call, or capturing it in a `go` statement | **E011** |
| Passing a function **variable** instead of a literal (`own.With(r, fn)`) | **E011**: the checker cannot verify a body it can't see. |

!!! note
    Prefer `With`/`WithMut` over `Deref`/`Ptr` for non-scalar `T`. For scalar or plain-value `T` (such as `int` or a struct of strings and ints), `Deref` and `Set` are simpler and never flagged.

### Field projections

`BorrowField` and `BorrowFieldMut` narrow a loan to one field. The checker records a **field-precise** loan when both conditions hold:

1. The first argument is a direct `x.Borrow()` / `x.BorrowMut()` call on an `own.Own`.
2. The projection is a literal of the form `func(s *T) *F { return &s.Field }`.

Field-precise loans on different fields do not conflict:

```go
p := own.New(Pair{A: 1, B: 2})
a := own.BorrowFieldMut(p.BorrowMut(), func(s *Pair) *int { return &s.A })
b := own.BorrowFieldMut(p.BorrowMut(), func(s *Pair) *int { return &s.B })
a.Set(10) // OK: loans on p.A and p.B are disjoint
b.Set(20)
```

In any other form, such as projecting from an existing `Ref`/`Mut` variable, the borrow covers the **whole** source.

Slice elements are different. Index projections (`s[0]` vs `s[1]`) always conflict conservatively, as in Rust. To mutate several elements, do it inside one `own.WithMutDo`, or split the slice into non-overlapping halves in a helper.

### Cloning to break a borrow

NLL cannot help when a slice must survive reusing its backing `bytes.Buffer` (for example, collecting serialized frames in a loop). Make an independent copy instead:

```go
var buf bytes.Buffer
var frames [][]byte
for _, rec := range records {
	buf.Reset()
	encodeRecord(&buf, rec)
	frames = append(frames, bytes.Clone(buf.Bytes())) // borrow ends here; each frame owns its bytes
}
```

For `own` values, `own.Clone` does the same with a deep-copy function:

```go
r := doc.Borrow()
copyOwner := own.Clone(r, func(d Doc) Doc {
	d.Tags = slices.Clone(d.Tags)
	return d
})
doc.Set(Doc{}) // OK: copyOwner shares nothing with doc
_ = copyOwner
```

### Converting to `Shared` before goroutines

A `Ref` and a `Mut` cannot enter a goroutine (E009). An `Own` can, but only if the parent never touches it again. To share read-only data, convert it to a `Shared[T]` and clone one handle per goroutine:

```go
cfg := own.New(Config{Host: "localhost", Port: 8080})
snap := own.NewShared(cfg.IntoInner()) // cfg is moved; touching it again is E001

var wg sync.WaitGroup
for i := 0; i < 4; i++ {
	h := snap.Clone()
	wg.Add(1)
	go func() {
		defer wg.Done()
		fmt.Println("worker sees port:", h.Deref().Port)
	}()
}
wg.Wait()
```

`sync.WaitGroup`, `sync.Mutex`, `sync.RWMutex`, and the `sync/atomic` types are `shared` in the built-in stdlib schema, so goroutines can capture them too.

### Sharing mutable state across goroutines with `Mutex` and `RWMutex`

When goroutines must **mutate** shared state (a counter, cache, or connection registry), wrap the data in `own.Mutex[T]` or `own.RWMutex[T]` so the lock owns the value:

```go
metrics := own.NewMutex(map[string]int{})

var wg sync.WaitGroup
for i := 0; i < 4; i++ {
	h := metrics.Clone()
	wg.Add(1)
	go func() {
		defer wg.Done()
		h.WithLock(func(g own.Mut[map[string]int]) {
			own.WithMutDo(g, func(m *map[string]int) {
				(*m)["requests"]++
			})
		})
	}()
}
wg.Wait()
```

Unlike a plain `*struct{ mu sync.Mutex; m map[string]int }`, the checker verifies that no goroutine can mutate the map without holding the lock, and that the `Mut[T]` guard (or any pointer/slice derived from it) cannot escape the `WithLock` callback (**E011** / **E010**).

### Lending a `Mut` without giving it away

A `Mut` is move-only. To keep the handle after a call, pass the callee a nested reborrow:

```go
func fill(m own.Mut[Buffer]) { /* ... */ }

m := buf.BorrowMut()
fill(m.ReborrowMut())
m.Set(Buffer{}) // m is still yours
```

### Disambiguating returned borrows

A function that takes several `Ref` parameters and returns a `Ref` is assumed to borrow from **all** of them. A one-line directive narrows that origin. The checker verifies the function body honors it:

```go
//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] { return a }
```

See [Inline directives](inline-directives.md#return-origins-named-lifetimes).

---

## Worked examples

### A borrow-checked store

Adapted from `examples/kvstore`. The store is owned, writers take a `Mut`, readers take a `Ref`, and snapshots become `Shared`:

```go
type Store struct{ data map[string]Record }

func NewStore() own.Own[Store] {
	return own.New(Store{data: make(map[string]Record)})
}

func Put(s own.Mut[Store], key, val string) {
	own.WithMutDo(s, func(st *Store) {
		st.data[key] = Record{Key: key, Value: val}
	})
}

func Get(s own.Ref[Store], key string) (Record, bool) {
	rec, ok := s.Deref().data[key] // inline projection: no alias is created
	return rec, ok
}

func IntoSnapshot(s own.Own[Store]) own.Shared[Store] {
	return own.NewShared(s.IntoInner())
}
```

### What gets rejected

```go
// E001: use after move
a := own.New(42)
b := own.Move(a)
_ = a.Get()

// E003: two live exclusive borrows
x := own.New(10)
m1 := x.BorrowMut()
m2 := x.BorrowMut()
m1.Set(1)
m2.Set(2)

// E004: a borrow hidden in a struct or closure keeps the loan live
r := x.Borrow()
cb := func() int { return r.Deref() }
x.Set(99)
_ = cb()

// E007: returning a borrow of a local
func bad() own.Ref[int] {
	local := own.New(42)
	return local.Borrow()
}

// E009: a non-Shared borrow captured by a goroutine
go func() { fmt.Println(r.Deref()) }()

// E010: shallow copy of a reference-bearing value
data := own.New([]byte("hello"))
alias := data.Borrow().Deref()

// E011: a raw pointer escaping a Mut
raw := x.BorrowMut().Ptr()
```

Each code is documented with notes and fixes in [Diagnostics](diagnostics.md). [Examples](examples.md) has more end-to-end programs, including the `webapi` service checked under `mode = "strict"`.
