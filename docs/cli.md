# CLI reference

`go-borrow` is the command-line front end to the checker. It loads Go packages
with the `go` tool, builds the layered [schema](schemas.md) registry, runs the
borrow checker over every function, and prints [diagnostics](diagnostics.md).

## Synopsis

```text
go-borrow [flags] [packages...]
```

```bash
go-borrow ./...                              # check every package in the current module
go-borrow -strict-drops ./...                # also report must_drop leaks (E008)
go-borrow -dir ../service ./internal/...     # check another module
go-borrow -schema ./ci/borrow/ ./...         # add explicit schema files or directories
go-borrow -json ./... > diagnostics.json     # machine-readable output
go-borrow -check-schema ./...                # only validate schemas against the code (E016)
go-borrow -schema-coverage ./...             # report which external calls have contracts
```

See [Getting started](getting-started.md) for installation.

## Flags

Put flags before package patterns. Go's `flag` package accepts both `-flag` and
`--flag`. Boolean flags take an optional `=true` or `=false`.

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-dir <path>` | `.` | Directory in which packages are resolved and from which workspace schemas are discovered. |
| `-schema <path>` | *(none)* | Explicit schema file or directory. Repeatable. |
| `-no-auto-schema` | `false` | Skip discovery of consumer workspace schemas (`.borrow/` and module-root schema files). |
| `-strict-drops` | `false` | Report `E008` when a `must_drop` resource can leave scope without being dropped. |
| `-json` | `false` | Write diagnostics (or the coverage report) to stdout as JSON. |
| `-dump-ir` | `false` | Print the lowered CFG-IR of every analyzed function to stdout. |
| `-check-schema` | `false` | Validate schemas against the installed packages instead of borrow-checking. |
| `-schema-coverage` | `false` | Report per-symbol schema coverage of external calls instead of borrow-checking. |
| `-h`, `-help` | | Print usage and exit `0`. |

### `-dir`

`-dir` sets the directory `go list` runs in, so package patterns resolve
relative to it. The path is made absolute first.

The **workspace root** for schema discovery is the root of the main Go module
containing `-dir` (the nearest ancestor with a `go.mod`), not `-dir` itself.
Running from a subdirectory still picks up the module's `.borrow/` directory.

### `-schema`

Adds a schema file (`*.borrow.toml`, `*.borrow.yaml`, `*.borrow.yml`) or a
directory. Directories load recursively in sorted path order. Repeat the flag to
add more. Explicit schemas are the last and highest consumer layer:

- they may annotate any symbol no producer has annotated,
- they override workspace (`.borrow/`) consumer entries,
- they may define [`[[policies]]`](policies.md),
- they **cannot** override producer contracts: the built-in standard-library
  schema, [inline `//borrow:` directives](inline-directives.md), and schemas
  shipped inside a package's own directory.

A path that does not exist is a configuration error (exit `2`):

```console
$ go-borrow -schema nope.borrow.toml ./...
go-borrow: analyzer: stat schema "nope.borrow.toml": stat nope.borrow.toml: no such file or directory
```

### `-no-auto-schema`

Disables workspace schema discovery (see [below](#schema-discovery)).
Producer contracts and any `-schema` paths still load. Use it to prove a check
passes on producer contracts alone, or to replace the workspace schemas
entirely with `-schema`.

### `-strict-drops`

Enables `E008` (must-drop resource leak). Without it, go-borrow still tracks
`must_drop` resources such as `*os.File`, `*sql.Rows`, and `net.Conn` for
use-after-close (`E001`) and double-close (`E002`). It does not require them to
be closed.

The flag sets the default for every package. A matching
[policy](policies.md) can override it per path. `mode = "strict"` always
enables it.

### `-json`

Writes one JSON array of diagnostics to stdout after all packages are checked.
Diagnostics are not written to stderr. A clean run prints `[]`.
See [JSON output](#json-output).

### `-dump-ir`

Prints the CFG-IR for every function in every analyzed package to stdout,
before that package's diagnostics. Checking still runs. Diagnostics and the exit
code are unchanged. See [IR dump](#ir-dump).

!!! warning
    `-dump-ir` and `-json` both write to stdout. Combined, the IR text comes
    before the JSON array, so the stream is not valid JSON.

### `-check-schema`

Validates every registered schema (from all layers, including nested `.borrow/`
directories) against the real packages. Each referenced type, function, method,
and `drop_method` must exist, and parameter and return arities must match.
Problems are reported as `E016`. This mode does **not** run borrow checking or
policy checks.

```console
$ cat .borrow/extra.borrow.toml
version = "1"

[packages."os".functions.OpenTypo]
returns = ["owned", "copy"]

$ go-borrow -check-schema ./...
error[E016]: schema for "os" references unresolved function "OpenTypo"
$ echo $?
1
```

!!! note
    A normal run also reports `E016`, but only for schema entries on packages
    the checked code imports (positioned at the import) and on the checked
    packages themselves. `-check-schema` also covers schema packages nothing
    imports, so use it for a schema repository.

### `-schema-coverage`

Lists every external function and method the checked packages call. Each entry
shows whether the call resolved to a declared contract (`contract`) or fell back
to inference from the Go signature (`inferred`). Use it to find missing schemas
before you enable `forbid_unannotated_imports` or `mode = "strict"`. Borrow
checking does not run. The exit code is `0` unless loading fails.

```console
$ go-borrow -schema-coverage ./...
Schema coverage: 4/4 external symbols contracted (6/6 calls), 0 inferred symbols (0 calls)
  [contract] fmt.Println (func, 3 call(s))
  [contract] os.(*File).Close (method, 1 call(s))
  [contract] os.(*File).Read (method, 1 call(s))
  [contract] os.Open (func, 1 call(s))
```

With `-json`, the report is one object:

```json
{
  "entries": [
    {
      "package": "os",
      "symbol": "(*File).Close",
      "kind": "method",
      "contracted": true,
      "call_count": 1,
      "callers": [
        "/home/you/hello/store/store.go:11"
      ]
    }
  ],
  "total_symbols": 4,
  "contracted_symbols": 4,
  "inferred_symbols": 0,
  "total_calls": 6,
  "contracted_calls": 6,
  "inferred_calls": 0
}
```

When both are given, `-schema-coverage` takes precedence over `-check-schema`.
`-strict-drops` and `-dump-ir` have no effect on it.

## Package patterns

Positional arguments pass unchanged to `go list -deps -json -export`, which runs
in `-dir`. Anything `go list` accepts works:

| Pattern | Meaning |
| :--- | :--- |
| *(none)* | `.`: the package in `-dir`. |
| `./...` | Every package under `-dir`. |
| `./internal/...` | A subtree. |
| `./cmd/server ./pkg/api` | Several packages. |
| `example.com/app/pkg/api` | An import path in the main module. |

Only matched packages are checked. Their dependencies load for type information,
author-shipped schemas, and inline directives, but are not checked.

`go list -export` compiles dependencies, so the first run with a fresh `GOCACHE`
is slower. A pattern that matches nothing, or code that does not type-check, is
a loading error (exit `2`).

## Schema discovery

Each run builds the registry in five layers. Earlier layers are producer
contracts and are locked. Later consumer layers can add to them but cannot
override them. [Schemas](schemas.md) covers precedence in full.

| Layer | Source | Affected by |
| :--- | :--- | :--- |
| 1 | Built-in standard-library schema (embedded in the binary) | always loaded |
| 2 | Inline `//borrow:` directives in checked packages and their dependencies | always loaded |
| 3 | `borrow.{toml,yaml,yml}` and `*.borrow.{toml,yaml,yml}` inside each dependency's and each checked package's directory, scoped to that package's own module (`[[policies]]` ignored) | always loaded |
| 4 | Workspace schemas: schema files at the module root, everything under `<module root>/.borrow/`, and any nested `.borrow/` directory between the module root and a package | `-no-auto-schema` disables |
| 5 | `-schema` files and directories, in command-line order | `-schema` |

A nested `.borrow/` directory applies only to packages in its subtree. A
`service/.borrow/policy.borrow.toml` affects `./service/...` but never a sibling
`./handlers/...` package.

## Output

### Text output

Diagnostics go to **stderr**, one per entry, each followed by indented notes:

```text
/home/you/hello/main.go:23:10: error[E003]: cannot borrow "acct" as mutable because it is also borrowed as immutable
  note: /home/you/hello/main.go:22:10: immutable borrow created here
  note: /home/you/hello/main.go:25:26: borrow later used here
/home/you/hello/main.go:28:24: error[E001]: use of moved value "acct"
  note: /home/you/hello/main.go:27:10: value own.Move() here
```

The format is `<file>:<line>:<col>: <severity>[<code>]: <message>`. File
paths are absolute, as `go list` reports them. Severity is `error`, or
`warning` for packages under a policy with `severity = "warning"`. A diagnostic
with no source position (for example, some `E016` entries from `-check-schema`)
omits the position prefix.

### JSON output

With `-json`, stdout receives one array of objects from the same run as above:

```json
[
  {
    "package": "example.com/hello",
    "function": "main",
    "code": "E003",
    "severity": "error",
    "position": "/home/you/hello/main.go:23:10",
    "message": "cannot borrow \"acct\" as mutable because it is also borrowed as immutable",
    "notes": [
      {
        "position": "/home/you/hello/main.go:22:10",
        "message": "immutable borrow created here"
      },
      {
        "position": "/home/you/hello/main.go:25:26",
        "message": "borrow later used here"
      }
    ]
  },
  {
    "package": "example.com/hello",
    "function": "main",
    "code": "E001",
    "severity": "error",
    "position": "/home/you/hello/main.go:28:24",
    "message": "use of moved value \"acct\"",
    "notes": [
      {
        "position": "/home/you/hello/main.go:27:10",
        "message": "value own.Move() here"
      }
    ]
  }
]
```

| Field | Type | Description |
| :--- | :--- | :--- |
| `package` | string | Import path of the checked package. |
| `function` | string | Enclosing function or method name. Empty for package-level diagnostics such as policy (`E012`–`E015`) and schema (`E016`) findings. |
| `code` | string | Stable diagnostic code, `E001`–`E016`. |
| `severity` | string | `"error"` or `"warning"`. |
| `position` | string | `file:line:col`. Omitted when unknown. |
| `message` | string | Human-readable description. |
| `notes` | array | Secondary locations, each `{ "position", "message" }`. Omitted when empty. `position` is omitted when unknown. |

Filter it with `jq`:

```bash
go-borrow -json ./... | jq -r '.[] | select(.severity == "error") | "\(.position) \(.code) \(.message)"'
```

### IR dump

`-dump-ir` shows what the checker analyzes: typed locals with their ownership
mode, basic blocks, and the moves, loans, and drops in each block. This example
dumps the fixed `store.FirstByte` from
[Getting started](getting-started.md#5-catch-a-leak-in-plain-standard-library-code):

```console
$ go-borrow -dump-ir ./store
fn FirstByte {
  local _0 (path): string [copy] [param]
  local _1 (f): *os.File [owned] [must_drop]
  local _2 (err): error [copy]
  local _3 ($t1): byte [copy]
  local _4 (buf): []byte [copy]
  local _5 (err): error [copy]
  local _6 ($t2): *os.File [mut]
  local _7 ($t3): []byte [mut]
  local _8 ($t4): byte [copy]
  local _9 ($t5): byte [copy]
  local _10 ($t6): untyped nil [copy]

  bb0 (entry):
    [0] read path
    [1] init f
    [2] init err
    [3] read err
    -> branch bb1, bb2

  bb1 (if.then):
    [0] drop f (unacquired on error path)
    [1] init $t1
    [2] return ($t1, err)
    -> return

  bb2 (if.after):
    [0] defer_drop f (defer Close())
    [1] init buf
    [2] write f
    [3] write buf
    [4] $t2 = &mut f (loan L0)
    [5] $t3 = &mut buf (loan L1)
    [6] read $t2
    [7] read $t3
    [8] init err
    [9] read err
    -> branch bb3, bb4

  bb3 (if.then):
    [0] init $t4
    [1] return ($t4, err)
    -> return

  bb4 (if.after):
    [0] read buf[_]
    [1] init $t6
    [2] return ($t5, $t6)
    -> return
}
```

The `os.Open` schema makes `f` an `[owned] [must_drop]` local. The `err != nil`
branch marks it unacquired (`bb1`). `defer f.Close()` becomes a `defer_drop`
that discharges it on every later exit. `f.Read(buf)` takes temporary mutable
loans (`L0`, `L1`) that end right after the call.
[Architecture](architecture.md) describes the IR and the passes that run over
it.

## Exit codes

| Code | Meaning |
| :--- | :--- |
| `0` | No error-severity diagnostics. Warnings alone (from `severity = "warning"` policies) still exit `0`. Also returned by `-h` and by a successful `-schema-coverage` run. |
| `1` | At least one error-severity diagnostic was reported. |
| `2` | Usage or configuration error: unknown flag, unresolvable `-dir`, missing `-schema` path, invalid schema file, `go` not found, or a package that fails to load or type-check. |

Errors with exit code `2` are printed to stderr with a `go-borrow:` prefix:

```console
$ go-borrow ./missing
go-borrow: analyzer: load packages: loader: go list -deps -json -- ./missing: exit status 1: stat /home/you/hello/missing: directory not found
```

## Environment

| Variable | Effect |
| :--- | :--- |
| `GO_BORROW_GO_BIN` | Path to the `go` binary used for `go list`. Defaults to `go` on `PATH`. If it points at a wrapper (such as Bazel's `@rules_go//go`), go-borrow resolves the real `$GOROOT/bin/go` behind it. |
| `GOFLAGS`, `GOCACHE`, `GOPATH`, `GOOS`, `GOARCH`, ... | Inherited by `go list`, so build tags, module mode (for example `-mod=vendor`), and the target platform apply as they would to `go build`. |

Without a usable `go` tool, loading fails with exit `2`:

```console
$ go-borrow ./...
go-borrow: analyzer: load packages: loader: go list -deps -json -- ./...: exec: "go": executable file not found in $PATH
```

## CI recipe

```yaml title=".github/workflows/borrow.yml"
name: borrow-check
on: [push, pull_request]
jobs:
  go-borrow:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version: "1.27.4"
      - run: go install github.com/uhvesta/go-borrow/cmd/go-borrow@latest
      - run: go-borrow -check-schema ./...
      - run: go-borrow -strict-drops ./...
```

For hermetic builds, use the [Bazel rule](bazel.md) instead.
