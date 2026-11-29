# go-borrow

Static ownership and borrow checking for standard Go — without forking the Go compiler, modifying the runtime, or adding external dependencies.

`go-borrow` brings compile-time move semantics, Non-Lexical Lifetimes (NLL), aliasing/mutation conflict detection, resource-leak checking (`must_drop`), and goroutine-escape checking to ordinary Go packages, including retroactive support for the Go standard library and third-party libraries.

---

## Overview — Borrow Checking in Go Without Forking the Compiler

`go-borrow` is built as a three-layer system that works alongside standard `go build` and Bazel:

1. **Generic Ownership Types (`own/`)**
   Lightweight generic handles — `own.Own[T]`, `own.Ref[T]`, `own.Mut[T]`, and `own.Shared[T]` — express single ownership, shared immutable borrows, exclusive mutable borrows, and thread-safe immutable shared values directly in standard Go. They compile cleanly with the stock Go toolchain with minimal runtime overhead.
2. **Retroactive Ownership Schemas (`schema/`)**
   Zero-dependency TOML and YAML schema parsers allow ownership modes, borrow relationships (`borrows_from`), and `must_drop` resource lifecycles to be attached to existing Go packages without modifying their source code. Both library authors (by shipping `borrow.toml` / `borrow.yaml` in their package directory) and library consumers (via workspace overrides or `-schema` flags) are supported.
3. **Static CFG-IR Borrow Checker (`ir/` + `borrowck/`)**
   Go ASTs and `go/types` information are lowered into an explicit control-flow-graph intermediate representation (CFG-IR) with places, field/deref/index projections, moves, loans, drops, and goroutine spawns. The borrow checker then runs three dataflow passes over each function:
   - **Backward NLL Liveness** (`borrowck/liveness.go`): computes per-program-point liveness so borrows end immediately after their last use rather than at lexical block exit.
   - **Forward Move, Initialization & Must-Drop Analysis** (`borrowck/moveck.go`): tracks owned-binding state across branches and loops, catching use-after-move, double moves, and leaked `must_drop` resources.
   - **Forward Origin & Loan Conflict Checking** (`borrowck/loanck.go`): tracks active shared and mutable loans per place and projection, catching aliasing/mutation conflicts, moves while borrowed, dangling borrows, and goroutine borrow escapes.

---

## Quick Start & Hermetic Bazel Build

`go-borrow` uses Bzlmod (`MODULE.bazel`) with `rules_go` pinned to **Go 1.27.4** for hermetic, reproducible builds and tests with zero third-party Go module dependencies.

### Run all tests

```bash
bazel test //...
```

### Run the end-to-end demo

The demo exercises NLL with `examples/kvstore` and `bytes.Buffer`, file persistence with `os.File` and `defer Close()`, ownership transfer into an `own.Shared[T]` snapshot read across goroutines, and a simulated third-party connection pool (`examples/thirdparty/pool`) annotated via an author-shipped `pool.borrow.toml`:

```bash
bazel run //examples/demo
```

### Build and run the `go-borrow` CLI

Build the checker binary:

```bash
bazel build //cmd/go-borrow
```

Self-check the entire `go-borrow` repository (including strict `must_drop` resource leak checking):

```bash
./bazel-bin/cmd/go-borrow/go-borrow_/go-borrow -strict-drops ./...
```

Or run against another Go module directory:

```bash
./bazel-bin/cmd/go-borrow/go-borrow_/go-borrow -dir /path/to/repo -strict-drops ./...
```

### CLI Flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-schema <path>` | *(none)* | Path to a `.borrow.toml`/`.borrow.yaml`/`.borrow.yml` file or directory containing schema files (repeatable). |
| `-strict-drops` | `false` | Report `E008` errors when `must_drop` resources exit scope without being dropped, moved, returned, or deferred. |
| `-dump-ir` | `false` | Print the lowered CFG-IR for each analyzed function to stdout. |
| `-json` | `false` | Emit diagnostics as structured JSON to stdout. |
| `-no-auto-schema` | `false` | Disable automatic discovery of author-shipped and workspace schemas. |
| `-dir <path>` | `.` | Working directory for resolving Go packages and workspace schemas. |

Exit codes: `0` when no errors are found, `1` when borrow-checking errors are reported, and `2` on CLI/loading/schema configuration errors.

---

## Generic Ownership API (`own` package)

Import `github.com/uhvesta/go-borrow/own` to annotate ownership and borrowing explicitly in Go code:

| Type / Function | Semantics |
| :--- | :--- |
| `own.Own[T]` | Exclusive single owner of a value of type `T`. Created with `own.New(v)`. |
| `(*Own[T]).Borrow() Ref[T]` | Creates a shared immutable borrow. Multiple `Ref[T]` borrows may coexist. |
| `(*Own[T]).BorrowMut() Mut[T]` | Creates an exclusive mutable borrow. Conflicts with any other active borrow or direct access. |
| `(*Own[T]).Get() T` | Reads a copy of the owned value (conflicts with an active `Mut[T]`). |
| `(*Own[T]).Set(v T)` / `Replace(v T) T` | Mutates the owned value (requires exclusive access). |
| `(*Own[T]).IntoInner() T` / `Drop()` | Consumes and invalidates the `Own[T]` handle. |
| `own.Move(o Own[T]) Own[T]` | Explicitly transfers ownership, marking the source binding as moved. |
| `own.Clone(r Ref[T], fn func(T) T) Own[T]` | Clones a borrowed value into a newly owned `Own[T]`. |
| `own.Ref[T]` | Shared immutable borrow (`Deref`, `Reborrow`, `own.BorrowField`, `own.BorrowSlice`). |
| `own.Mut[T]` | Exclusive mutable borrow (`Deref`, `Set`, `Ptr`, `AsRef`, `ReborrowMut`, `own.BorrowFieldMut`). |
| `own.Shared[T]` | Thread-safe immutable shared handle (`own.NewShared`, `Clone`, `Deref`), safe to share across goroutines. |

### Example: Non-Lexical Lifetimes (NLL), Moves, and Shared Snapshots

```go
package main

import (
	"fmt"
	"sync"

	"github.com/uhvesta/go-borrow/own"
)

type Config struct {
	Host string
	Port int
}

func main() {
	cfg := own.New(Config{Host: "localhost", Port: 8080})

	// Shared immutable borrow.
	r := cfg.Borrow()
	host := own.BorrowField(r, func(c *Config) *string { return &c.Host })
	fmt.Println("host:", host.Deref())

	// Last use of `r` and `host` was above. Under NLL, the shared loan ends
	// immediately, so taking an exclusive mutable borrow in the same block is valid.
	m := cfg.BorrowMut()
	m.Ptr().Port = 9090

	// Transfer ownership into a thread-safe immutable Shared[T] snapshot.
	snap := own.NewShared(cfg.IntoInner())
	// `cfg` is now moved; any subsequent access triggers E001 (use after move).

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		s := snap.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			fmt.Println("worker sees port:", s.Deref().Port)
		}()
	}
	wg.Wait()
}
```

---

## Retroactive Ownership Schemas (TOML & YAML)

External packages — including the Go standard library and third-party modules — do not need to import `own` or change a single line of code. Ownership contracts are declared retroactively in `.borrow.toml`, `.borrow.yaml`, or `.borrow.yml` files using built-in, zero-dependency parsers.

### Ownership Modes

| Mode | Meaning |
| :--- | :--- |
| `copy` | Freely copyable value with no move or borrow restrictions. |
| `owned` | Move-only owned resource (optionally `must_drop = true` with `drop_methods`). |
| `ref` | Shared immutable borrow (optionally tied to a source via `borrows_from`). |
| `mut` | Exclusive mutable borrow (optionally tied to a source via `borrows_from`). |
| `move` | Consumes and invalidates the receiver or argument. |
| `shared` | Thread-safe handle copyable across goroutines. |

### TOML Example (`.borrow.toml`)

```toml
version = "1"

[packages."example.com/thirdparty/pool".types.Pool]
mode = "shared"
doc = "Thread-safe connection pool handle."

[packages."example.com/thirdparty/pool".types.Conn]
mode = "owned"
must_drop = true
drop_methods = ["Release"]
doc = "Exclusively leased connection; must be released before leaving scope."

[packages."example.com/thirdparty/pool".functions.NewPool]
params = ["copy"]
returns = ["shared"]

[packages."example.com/thirdparty/pool".methods."(*Pool).Acquire"]
receiver = "ref"
returns = ["owned", "copy"]

[packages."example.com/thirdparty/pool".methods."(*Conn).Exec"]
receiver = "mut"
params = ["copy"]
returns = ["copy"]

[packages."example.com/thirdparty/pool".methods."(*Conn).Buffer"]
receiver = "ref"
returns = [{ mode = "ref", borrows_from = "receiver" }]

[packages."example.com/thirdparty/pool".methods."(*Conn).Release"]
receiver = "move"
returns = ["copy"]
```

### YAML Example (`.borrow.yaml` / `.borrow.yml`)

```yaml
version: "1"
packages:
  "example.com/thirdparty/pool":
    types:
      Pool:
        mode: shared
        doc: "Thread-safe connection pool handle."
      Conn:
        mode: owned
        must_drop: true
        drop_methods: [Release]
        doc: "Exclusively leased connection; must be released before leaving scope."
    functions:
      NewPool:
        params: [copy]
        returns: [shared]
    methods:
      "(*Pool).Acquire":
        receiver: ref
        returns: [owned, copy]
      "(*Conn).Exec":
        receiver: mut
        params: [copy]
        returns: [copy]
      "(*Conn).Buffer":
        receiver: ref
        returns:
          - mode: ref
            borrows_from: receiver
      "(*Conn).Release":
        receiver: move
        returns: [copy]
```

### Splitting Schemas Across Multiple Files

Library authors and consumers can split ownership definitions for one or more libraries across as many `.borrow.toml` / `.borrow.yaml` files as they like — entries for the same package are deep-merged per symbol:

1. **Multiple files in a directory**: Drop `conn.borrow.toml`, `tx.borrow.yaml`, etc. in the package directory or under `.borrow/` (nested subdirectories under `.borrow/` and `-schema <dir>` are loaded recursively in sorted path order).
2. **`includes` in a schema file**: Compose split files explicitly (with relative paths or globs; parent entries override included entries, with cycle detection):
   ```toml
   version = "1"
   includes = [
     "schemas/conn.borrow.toml",
     "schemas/tx.borrow.yaml",
     "schemas/extra/*.borrow.*",
   ]
   ```
3. **Repeatable `-schema` CLI flags**: Pass `-schema a.borrow.toml -schema b.borrow.yaml -schema ./custom-schemas/`.

### 4-Tier Schema Precedence

Schemas are merged per symbol in four layers, where later layers override earlier ones:

1. **Built-in stdlib schema** (`schema/stdlib.borrow.toml`, embedded via `go:embed` in `schema.DefaultRegistry()`).
2. **Author-shipped package schemas**: any `borrow.{toml,yaml,yml}` or `*.borrow.{toml,yaml,yml}` file located inside imported dependency package directories (first) and target package directories (second). See `examples/thirdparty/pool/pool.borrow.toml` for a working example.
3. **Consumer workspace schemas**: schema files placed in the working directory (`-dir`) and `<dir>/.borrow/`.
4. **Explicit `-schema` CLI flags** *(highest precedence)*: files or directories passed on the command line, loaded in the order specified.

Automatic discovery of tiers 2 and 3 can be disabled with `-no-auto-schema`.

### Built-in Standard Library Coverage (14 Packages)

`schema/stdlib.borrow.toml` ships with retroactive specifications for 14 Go standard library packages:

| Package | Highlights |
| :--- | :--- |
| `bufio` | `Reader`, `Writer`, `Scanner` (`owned`); `(*Scanner).Bytes` borrows `ref` from `receiver` |
| `bytes` | `Buffer` (`owned`); `NewBuffer` moves initial slice; `(*Buffer).Bytes` borrows `ref` from `receiver` |
| `context` | `Context` (`shared`); `Background`, `TODO`, `WithCancel`, `WithTimeout`, `WithDeadline`, `WithValue` |
| `database/sql` | `DB` (`shared`); `Rows` (`owned`, `must_drop`: `Close`); `Tx` (`owned`, `must_drop`: `Commit`/`Rollback`) |
| `encoding/json` | `Encoder`, `Decoder` (`owned`); `Marshal` (`ref`), `Unmarshal` (`ref`, `mut`) |
| `fmt` | `Print*`, `Sprint*`, `Fprint*` take variadic `ref` arguments so printing never moves owned values |
| `io` | `Copy`, `ReadAll`, `WriteString`; `LimitReader` returns a `ref` borrowing from `param:0` |
| `maps` | `Clone`, `Copy`, `Keys`, `Values`, `Equal`, `DeleteFunc` |
| `net/http` | `Client` (`shared`); `Request`, `Response` (`owned`); `Get`, `Post`, `NewRequest`, `(*Client).Do` |
| `os` | `File` (`owned`, `must_drop`: `Close`); `Open`, `Create`, `OpenFile`, `CreateTemp`, `ReadFile`, `WriteFile`, `(*File).Close` (`move`) |
| `slices` | `Clone`, `Sort`, `SortFunc`, `Contains`, `Index`, `Equal`, `Reverse`; `Compact` returns `mut` borrowing from `param:0` |
| `strings` | `Builder` (`owned`, non-copyable after write); `Clone`, `Write`, `WriteString`, `String`, `Len`, `Reset` |
| `sync` | `Mutex`, `RWMutex`, `WaitGroup` (`shared`) with `Lock`/`Unlock`/`RLock`/`RUnlock` receiver modes |
| `time` | `Time`, `Duration` (`copy`); `Timer`, `Ticker` (`owned`, `must_drop`: `Stop`) |

---

## Diagnostics Reference (`E001`–`E009`)

Every diagnostic includes the source position (`file:line:col`), a stable error code, a clear description, and contextual notes pointing to the originating move or active borrow.

| Code | Name | Description |
| :--- | :--- | :--- |
| `E001` | Use after move | An owned binding was read, borrowed, or dereferenced after its ownership was moved or consumed (e.g., after `own.Move`, `IntoInner`, `Drop`, or `(*os.File).Close`). |
| `E002` | Double move | An owned binding was moved or consumed more than once. |
| `E003` | Borrow conflict | An exclusive mutable borrow (`Mut`) overlaps with another live shared (`Ref`) or mutable (`Mut`) borrow of the same place (or overlapping field/projection). |
| `E004` | Mutate while borrowed | A place was written to or mutably accessed while an active borrow of that place is still live. |
| `E005` | Read while mutably borrowed | A place was read while an exclusive mutable borrow (`Mut`) of that place is still live. |
| `E006` | Move while borrowed | An owned binding was moved or dropped while one or more borrows referencing it are still live. |
| `E007` | Dangling borrow | A borrow escapes the lifetime of its owner (for example, returning a borrow of a local variable). |
| `E008` | Must-drop resource leak | A `must_drop` resource (such as `*os.File`, `*sql.Rows`, `*sql.Tx`, `*time.Timer`, or a schema-annotated type) exits scope without being dropped, moved, returned, or deferred. Enabled via `-strict-drops`. |
| `E009` | Goroutine borrow escape | A non-`Shared` borrow (`Ref` or `Mut`) is captured by a `go` statement, risking a data race or use-after-free across goroutines. |

---

## Architecture

```mermaid
flowchart LR
    Src["Go Source Files\n(using own.* / stdlib / 3rd-party)"] --> Loader["loader/\nGo packages + go/types"]
    Schemas["TOML / YAML Schemas\n(stdlib + author + workspace + -schema)"] --> SchemaReg["schema/\nRegistry (4-tier merge)"]
    Loader --> IR["ir/\nCFG-IR Builder"]
    SchemaReg --> IR
    IR --> Liveness["borrowck/liveness.go\nBackward NLL Liveness"]
    IR --> MoveCk["borrowck/moveck.go\nForward Move & Must-Drop"]
    Liveness --> LoanCk["borrowck/loanck.go\nForward Origin & Loan Conflicts"]
    IR --> LoanCk
    MoveCk --> Diags["Diagnostics (E001–E009)\nText / JSON"]
    LoanCk --> Diags
```

### Package Breakdown

| Package | Responsibility |
| :--- | :--- |
| `own/` | Standard-Go generic ownership and borrowing library (`Own[T]`, `Ref[T]`, `Mut[T]`, `Shared[T]`). |
| `schema/` | Zero-dependency TOML and YAML parsers, schema validation, 4-tier `Registry`, and the embedded 14-package `stdlib.borrow.toml`. |
| `ir/` | CFG-IR definitions (`Function`, `BasicBlock`, `Place`, `Projection`, `Stmt`, `Terminator`), AST+`go/types` lowering (`builder.go`), and IR pretty-printer (`print.go`). |
| `borrowck/` | Dataflow borrow-checking passes (`liveness.go`, `moveck.go`, `loanck.go`), driver (`check.go`), and diagnostic formatting (`diag.go`). |
| `loader/` | Go package loader using `go list -json` + `go/parser` + `go/types` with dependency directory discovery for author-shipped schemas. |
| `cmd/go-borrow/` | Command-line interface supporting multi-package analysis, layered schema discovery, `-strict-drops`, `-dump-ir`, and `-json` output. |
| `examples/` | End-to-end examples: `examples/kvstore` (owned key-value store with file persistence and snapshots), `examples/thirdparty/pool` (third-party library with author-shipped `pool.borrow.toml`), and `examples/demo` (runnable showcase). |
