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

See [EXAMPLES.md](EXAMPLES.md) for concrete Go bugs `go-borrow` prevents (including on unmodified stdlib code) and practical patterns/workarounds.

---

## Quick Start & Hermetic Bazel Build

`go-borrow` uses Bzlmod (`MODULE.bazel`) with `rules_go` pinned to **Go 1.27.4** for hermetic, reproducible builds and tests with zero third-party Go module dependencies.

### Run all tests

```bash
bazel test //...
```

### Run the end-to-end demo & Web API example

The CLI demo exercises NLL with `examples/kvstore` and `bytes.Buffer`, file persistence with `os.File` and `defer Close()`, ownership transfer into an `own.Shared[T]` snapshot read across goroutines, and a simulated third-party connection pool (`examples/thirdparty/pool`) annotated via an author-shipped `pool.borrow.toml`:

```bash
bazel run //examples/demo
```

The Web API example (`examples/webapi/`) is a full CRUD JSON REST API built with **`github.com/gorilla/mux`**, **`database/sql`** (backed by a pure-Go transactional driver `memdb`), and **`own.*`** — checked under **`mode = "strict"`** via consumer schemas in `examples/webapi/.borrow/` (`gorilla_mux.borrow.toml`, `sql_ext.borrow.toml`, `policy.borrow.toml`):

```bash
bazel test //examples/webapi/...   # runs httptest CRUD suite + strict webapi_borrow_test
bazel run //examples/webapi:server # starts the HTTP server on :8080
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
| `-no-auto-schema` | `false` | Disable automatic discovery of consumer workspace schemas (producer contracts still load). |
| `-check-schema` | `false` | Validate registered schemas against installed Go types, functions, and methods (`E016`). |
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

### Inline `//borrow:` Doc Directives (Named Lifetimes)

Authors can also annotate types, functions, and methods directly in Go doc comments without a separate schema file — including disambiguating named lifetimes across multiple reference parameters:

```go
//borrow:owned must_drop drop=Close
type Handle struct { /* ... */ }

//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] {
    return a
}
```

### 5-Tier Schema Precedence & Producer Authority

Schemas are loaded per symbol across five layers, with **producer authority** over any symbol a producer annotates:

1. **Built-in stdlib schema** (`schema/stdlib.borrow.toml`, embedded via `go:embed` in `schema.DefaultRegistry()`).
2. **Inline `//borrow:` doc directives** extracted directly from Go source declarations (including imported dependencies).
3. **Author-shipped package schemas**: any `borrow.{toml,yaml,yml}` or `*.borrow.{toml,yaml,yml}` file located inside imported dependency package directories and target package directories (scoped to that package's own Go module; `[[policies]]` are ignored when imported). See `examples/thirdparty/pool/pool.borrow.toml` for a working example.
4. **Consumer workspace schemas**: schema files placed in the working directory (`-dir`) and recursively under `<dir>/.borrow/`. Can annotate any unannotated symbol or external package and configure `[[policies]]`, but cannot override symbols already defined by a producer (Tiers 1–3).
5. **Explicit `-schema` CLI flags**: files or directories (loaded recursively) passed on the command line, in the order specified. Can override Tier 4 consumer entries and set `[[policies]]`, but cannot override producer-defined symbols.

Automatic discovery of consumer workspace schemas (Tier 4) can be disabled with `-no-auto-schema`; producer contracts (Tiers 1–3) always load.

### Built-in Standard Library Coverage (30 Packages)

`schema/stdlib.borrow.toml` ships with retroactive specifications for 30 Go standard library packages (including interface methods such as `io.Closer`, `io.ReadCloser`, `net.Conn`, `net.Listener`, and `hash.Hash`):

`archive/tar`, `archive/zip`, `bufio`, `bytes`, `compress/gzip`, `context`, `crypto/tls`, `database/sql`, `encoding/csv`, `encoding/json`, `encoding/xml`, `fmt`, `hash`, `io`, `log/slog`, `maps`, `net`, `net/http`, `net/url`, `os`, `os/exec`, `path/filepath`, `regexp`, `slices`, `sort`, `strconv`, `strings`, `sync`, `sync/atomic`, `time`.

---

## Reusable Bazel Rule (`bzl/go_borrow.bzl`)

Add hermetic borrow checking to any Bazel target in a few lines:

```starlark
load("//bzl:go_borrow.bzl", "go_borrow_test")

go_borrow_test(
    name = "my_borrow_test",
    packages = ["./pkg/..."],
    srcs = [":workspace_srcs"],
    strict_drops = True,
)
```

This repository runs `//:self_borrow_test` via `go_borrow_test` as part of `bazel test //...`.

---

## Path-Based Enforcement Policies (`[[policies]]`)

To prevent developers from bypassing `go-borrow` in critical packages (e.g., falling back to `unsafe`, raw `*T` pointers, unannotated third-party libraries, or unchecked inline `//borrow:` directives) while still allowing audited low-level packages (like arenas or FFI layers), define `[[policies]]` in TOML or `policies:` in YAML in your workspace schema or explicit `-schema` files. Later matching rules override earlier ones (omitting `mode` patches only the specified fields; specifying `mode` resets to that mode's defaults):

```toml
version = "1"

[[policies]]
paths = ["github.com/acme/app/**"]
mode = "strict"                     # strict_drops, forbid_unsafe, forbid_raw_pointers, forbid_unannotated_imports, inline_directives = "deny"
forbid_reflect = true
allow_unannotated_imports = ["example.org/legacy"] # caller-side exemption for a legacy dep
allow_inline_directives = ["lifetime"] # permit pure own.Ref/own.Mut lifetime tie-breakers

[[policies]]
paths = ["github.com/acme/app/rollout/**"]
mode = "strict"
severity = "warning"                # emit rollout diagnostics as warnings (exit 0) before enforcing in CI

[[policies]]
paths = ["github.com/acme/app/core/slices"]
expect_inline_directives = ["(*Buf).Slice"] # allow and warn if the expectation becomes stale

[[policies]]
paths = ["github.com/acme/app/core/payments/**"]
inline_directives = "forbid"        # Rust-style irreversible forbid (cannot be weakened or allowlisted)

[[policies]]
paths = ["github.com/acme/app/internal/arena/**"]
mode = "disabled"                   # audited escape hatch (protect this config file with CODEOWNERS)
```

---

## Diagnostics Reference (`E001`–`E016`)

Every diagnostic includes the source position (`file:line:col`), a stable error code, a clear description, and contextual notes pointing to the originating move or active borrow.

| Code | Name | Description |
| :--- | :--- | :--- |
| `E001` | Use after move | An owned binding was read, borrowed, or dereferenced after its ownership was moved or consumed (e.g., after `own.Move`, `IntoInner`, `Drop`, or `(*os.File).Close`). |
| `E002` | Double move | An owned binding was moved or consumed more than once. |
| `E003` | Borrow conflict | An exclusive mutable borrow (`Mut`) overlaps with another live shared (`Ref`) or mutable (`Mut`) borrow of the same place (or overlapping field/projection). |
| `E004` | Mutate while borrowed | A place was written to or mutably accessed while an active borrow of that place is still live (including borrows stored inside structs or captured by closures). |
| `E005` | Read while mutably borrowed | A place was read while an exclusive mutable borrow (`Mut`) of that place is still live. |
| `E006` | Move while borrowed | An owned binding was moved or dropped while one or more borrows referencing it are still live. |
| `E007` | Dangling borrow | A borrow escapes the lifetime of its owner (for example, returning a borrow, a struct containing a borrow, or a closure capturing a borrow of a local variable). |
| `E008` | Must-drop resource leak | A `must_drop` resource (such as `*os.File`, `net.Conn`, `io.Closer`, `*sql.Rows`, `*sql.Tx`, `*time.Timer`, or a schema-annotated type) exits scope without being dropped, moved, returned, or deferred (including `defer func() { f.Close() }()`). Enabled via `-strict-drops`. |
| `E009` | Goroutine borrow escape | A non-`Shared` borrow (`Ref` or `Mut`) or still-used owned value is captured by a `go` statement, risking a data race across goroutines. |
| `E010` | Shallow-copy alias | `Own.Get()`, `Ref.Deref()`, or `Mut.Deref()` was assigned/returned for a non-copyable inner type containing slices, maps, pointers, channels, funcs, or interfaces. Use `own.With` / `own.WithMut` or direct field projection instead. |
| `E011` | Raw pointer escape | `Mut.Ptr()` was assigned, returned, or passed out instead of mutating fields in place. Use in-place field writes or `own.WithMut` / `own.WithMutDo`. |
| `E012` | Forbidden `unsafe` / `reflect` | Importing `"unsafe"` (or `"reflect"` when `forbid_reflect = true`) is disallowed by the package's path policy. |
| `E013` | Forbidden raw pointer | Declaring a raw `*T` type or taking `&x` is disallowed by `forbid_raw_pointers` in strict paths unless `T` is schema-annotated or inside `own.With` / `own.WithMut` / `own.BorrowField`. |
| `E014` | Unannotated import | Importing an external package without a registered `.borrow.toml` / `.borrow.yaml` schema is disallowed by `forbid_unannotated_imports` in strict paths. |
| `E015` | Disallowed inline directive | An inline `//borrow:` directive is disallowed by `inline_directives` (`warn` / `deny` / `forbid`), or an `expect_inline_directives` entry is unfulfilled (stale). |
| `E016` | Invalid/stale schema entry | A registered schema references an unresolved type, function, method, or `drop_method`, or declares an incompatible parameter/return arity against the installed package. |

---

## Architecture

```mermaid
flowchart LR
    Src["Go Source Files\n(own.* / //borrow: / stdlib / 3rd-party)"] --> Loader["loader/\nBatched go list + go/types"]
    Schemas["TOML / YAML Schemas\n(5-tier merge + includes + recursive dirs)"] --> SchemaReg["schema/\nRegistry"]
    Loader --> IR["ir/\nCFG-IR Builder + Directives"]
    SchemaReg --> IR
    IR --> Liveness["borrowck/liveness.go\nBackward NLL Liveness"]
    IR --> MoveCk["borrowck/moveck.go\nForward Move & Must-Drop"]
    Liveness --> LoanCk["borrowck/loanck.go\nForward Origin, Loan & Escape Checks"]
    IR --> LoanCk
    MoveCk --> Diags["Diagnostics (E001–E011)\nText / JSON"]
    LoanCk --> Diags
```

### Package Breakdown

| Package | Responsibility |
| :--- | :--- |
| `own/` | Standard-Go generic ownership and borrowing library (`Own[T]`, `Ref[T]`, `Mut[T]`, `Shared[T]`, `With`, `WithMut`, `WithMutDo`). |
| `schema/` | Zero-dependency TOML and YAML parsers (supporting multi-line strings, `[[array_of_tables]]`, block scalars, anchors/aliases, `includes`, globs, recursive dirs), validation, `Registry`, and the embedded 30-package `stdlib.borrow.toml`. |
| `ir/` | CFG-IR definitions, AST+`go/types` lowering (`builder.go`, including struct borrows, closures, `defer func()`, interface dispatch), inline `//borrow:` directive extractor (`directives.go`), and IR pretty-printer (`print.go`). |
| `borrowck/` | Dataflow borrow-checking passes (`liveness.go`, `moveck.go`, `loanck.go`), driver (`check.go`), and diagnostic formatting (`diag.go`, `E001`–`E011`). |
| `loader/` | Batched Go package loader using `go list -deps -json -export` with process-wide stdlib export caching and dependency directory discovery. |
| `analyzer/` | Programmatic package-checking API with 5-tier schema registry assembly for linters, custom drivers, and CI tools. |
| `bzl/` | Reusable Bazel Starlark rule `go_borrow_test` (`bzl/go_borrow.bzl`) for hermetic borrow checking in Bazel builds. |
| `cmd/go-borrow/` | Command-line interface supporting multi-package analysis, layered schema discovery, `-strict-drops`, `-dump-ir`, and `-json` output. |
| `examples/` | End-to-end examples: `examples/kvstore` (owned key-value store with file persistence and snapshots), `examples/thirdparty/pool` (third-party library with author-shipped `pool.borrow.toml`), and `examples/demo` (runnable showcase). |
