# go-borrow

> [!WARNING]
> This is an experiment, not a tool you should adopt. The checker has known gaps and will miss real bugs. Even with no gaps, it wouldn't be worth using: in Rust, borrow checking pays for itself because it lets the compiler drop the garbage collector and runtime checks. Go still has its GC and runtime, so you get none of that performance. What's left is a partial correctness guarantee, and that doesn't justify the extra annotations and friction.

go-borrow is a static ownership and borrow checker for standard Go.

It reports use-after-move and double moves, borrow conflicts under non-lexical lifetimes (NLL), aliasing-XOR-mutation violations, leaked `must_drop` resources (such as unclosed files), and borrows that escape into goroutines. Mark ownership in your own code with the generic `own.*` types. For the standard library and third-party packages, describe ownership in TOML or YAML schemas, so their source stays unchanged. The checker lowers Go source into a control-flow-graph IR and runs dataflow passes over it. It runs alongside the stock Go toolchain without forking the compiler or modifying the runtime.

Full documentation: https://uhvesta.github.io/go-borrow/

## Example

```go
package main

import (
	"fmt"
	"os"
	"sync"
)

type Counter struct{ Hits int }

func countHits() int {
	c := &Counter{}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Hits++
		}()
	}
	wg.Wait()
	return c.Hits
}

func readSize(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	f.Close()
	return info.Size(), nil
}

func loadConfig(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	var buf [64]byte
	_, err = f.Read(buf[:])
	return err
}

func main() {
	fmt.Println("hits:", countHits())
	fmt.Println(readSize("config.json"))
	fmt.Println(loadConfig("config.json"))
}
```

This program compiles with `go build`. go-borrow rejects it with inline diagnostics:

```console
$ go-borrow -strict-drops ./...
error[E009]: cannot mutate unowned pointer/slice/map "c" in goroutine while still used after spawn; wrap shared mutable state in own.Mutex[T] or own.RWMutex[T]
  --> main.go:16:3
   |
16 |         go func() {
   |         ^^ cannot mutate unowned pointer/slice/map "c" in goroutine while still used after spawn; wrap shared mutable state in own.Mutex[T] or own.RWMutex[T]
   |         -- value later used here
   |

error[E002]: cannot drop "f": a deferred drop is already scheduled
  --> main.go:36:2
   |
36 |     f.Close()
   |     ^^^^^^^^^ cannot drop "f": a deferred drop is already scheduled
   |

error[E008]: owned resource "f" must be closed, dropped, moved, or returned on every exit path
  --> main.go:41:2
   |
41 |     f, err := os.Open(path)
   |     ^ owned resource "f" must be closed, dropped, moved, or returned on every exit path
   |
```

The checker prints absolute file paths. They are shortened here.

None of these functions need `own.*` annotations. `*os.File`'s contract comes from the built-in stdlib schema, and unsynchronized pointer writes across goroutines are checked directly.

## Install

go-borrow requires Go 1.27.4 or later. It has no third-party Go dependencies. It calls `go list` at run time, so `go` must be on `PATH`, or you can set `GO_BORROW_GO_BIN` to a Go binary.

```bash
go install github.com/uhvesta/go-borrow/cmd/go-borrow@latest
```

To build from a checkout:

```bash
go build -o go-borrow ./cmd/go-borrow
# or
bazel build //cmd/go-borrow   # binary at bazel-bin/cmd/go-borrow/go-borrow_/go-borrow
```

## Usage

```bash
go-borrow ./...                              # check packages in the current module
go-borrow -strict-drops ./...                # also report must_drop leaks (E008)
go-borrow -dir /path/to/module ./...         # check another module
go-borrow -schema ./schemas -json ./...      # add schema files, emit JSON
```

| Flag | Meaning |
| :--- | :--- |
| `-schema <path>` | Schema file or directory to load. Repeatable. |
| `-strict-drops` | Report `must_drop` resources that leave scope without being released (E008). |
| `-dir <path>` | Directory that packages and workspace schemas resolve from (default `.`). |
| `-json` | Print diagnostics as JSON on stdout. |
| `-dump-ir` | Print the lowered CFG-IR for each function. |
| `-no-auto-schema` | Skip discovery of consumer workspace schemas. Producer schemas still load. |
| `-check-schema` | Check registered schemas against the installed packages (E016). |
| `-schema-coverage` | Per symbol, report whether an external call has a declared schema or falls back to inferred behavior. |
| `-manifest <file.json>` | Load a single package hermetically from a JSON manifest (pre-compiled `.x`/`.a` exports, no `go list`). Used by `go_borrow_aspect`. |
| `-stamp <path>` | Write a stamp file on success (optional override for `stamp_file` in manifest mode). |

Exit codes: `0` for no errors, `1` when the checker reports errors, and `2` for usage, loading, or schema configuration errors. Diagnostics that a policy downgrades to warnings do not change the exit code.

Diagnostic codes run from E001 to E016. See [docs/diagnostics.md](docs/diagnostics.md) for the full list.

### Bazel

Enable hermetic, per-target borrow checking across your entire Bazel workspace with one `.bazelrc` line (no `go list`, no vendoring, and no per-package test targets):

```text title=".bazelrc"
build --aspects=@go_borrow//bzl:aspect.bzl%go_borrow_aspect --output_groups=+go_borrow
build --@go_borrow//bzl:strict_drops=true
```

You can also wire third-party author schemas from `go_deps` or community schema bundles via `@go_borrow//bzl:extensions.bzl%go_borrow_schemas`, or use `go_borrow_aspect_test` / `go_borrow_test`. See [docs/bazel.md](docs/bazel.md).

## Learn more

- [Getting started](docs/getting-started.md)
- [CLI reference](docs/cli.md)
- [Bazel integration](docs/bazel.md)
- [Ownership API (`own` package)](docs/ownership-api.md)
- [Schemas for stdlib and third-party packages](docs/schemas.md)
- [Inline `//borrow:` directives](docs/inline-directives.md)
- [Path-based enforcement policies](docs/policies.md)
- [Diagnostics reference](docs/diagnostics.md)
- [Architecture](docs/architecture.md)
- [Examples](docs/examples.md)

## Development

The repository builds with Bazel (Bzlmod). `rules_go` pins Go 1.27.4.

```bash
bazel test //...                    # unit tests, examples, and a go-borrow self-check
bazel run //examples/demo           # end-to-end demo
bazel test //examples/webapi/...    # gorilla/mux + database/sql REST API, checked in strict mode
bazel run //examples/webapi:server  # serve the example API on :8080
```

To run the checker on this repository:

```bash
./bazel-bin/cmd/go-borrow/go-borrow_/go-borrow -strict-drops ./...
```

## Acknowledgements

Inspired by [borrIR](https://github.com/fzakaria/borrir).

## License

MIT. See [LICENSE](LICENSE).
