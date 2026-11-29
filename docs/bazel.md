# Bazel

go-borrow ships a Bazel test rule, `go_borrow_test`, defined in
[`bzl/go_borrow.bzl`](https://github.com/uhvesta/go-borrow/blob/main/bzl/go_borrow.bzl).
A `go_borrow_test` target builds the [CLI](cli.md) from source, copies your Go
sources into a scratch workspace in the test sandbox, and runs the checker there
with the Bazel-managed Go SDK. Borrow-check failures become test failures, so
`bazel test //...` enforces them like any other test.

## Quick example

```starlark title="BUILD.bazel"
load("@go_borrow//bzl:go_borrow.bzl", "go_borrow_test")

filegroup(
    name = "go_srcs",
    srcs = glob(
        ["go.mod", "go.sum", "**/*.go", "**/*.borrow.toml", "**/*.borrow.yaml"],
        exclude = ["bazel-*/**"],
        allow_empty = True,
    ),
)

go_borrow_test(
    name = "borrow_test",
    srcs = [":go_srcs"],
    strict_drops = True,
)
```

```console
$ bazel test //:borrow_test
...
//:borrow_test                                                  PASSED
```

Inside the go-borrow repository itself, load the rule by its local label,
`//bzl:go_borrow.bzl`.

## Using go-borrow from another repository

The repository is a Bzlmod module named `go_borrow` (version `0.1.0`). It is
not published to the Bazel Central Registry. Add it with `bazel_dep` and pin the
source with an override:

=== "git_override"

    ```starlark title="MODULE.bazel"
    bazel_dep(name = "go_borrow", version = "0.1.0")
    git_override(
        module_name = "go_borrow",
        remote = "https://github.com/uhvesta/go-borrow.git",
        commit = "<commit sha>",  # pin a specific commit
    )
    ```

=== "local_path_override"

    ```starlark title="MODULE.bazel"
    bazel_dep(name = "go_borrow", version = "0.1.0")
    local_path_override(
        module_name = "go_borrow",
        path = "../go-borrow",  # a local checkout
    )
    ```

`go_borrow` brings in `rules_go` (`0.65.0`) and `gazelle` (`0.54.0`) and
registers a Go `1.27.4` SDK. A consumer that only runs `go_borrow_test` needs no
Go rules of its own. If your root module already uses `rules_go`, Bazel's
version resolution picks the higher `rules_go` version. Your own `go_sdk`
registration takes precedence. Make sure the Go SDK you select is at least
1.27.4.

### Requirements for the consumer workspace

The test copies every file in `srcs` to the same relative path under a scratch
workspace root (`$TEST_TMPDIR/workspace`) and runs `go-borrow -dir <that root>`.
This has several consequences:

- **`go.mod` must be in `srcs`** and must sit at the repository root.
  `packages` patterns resolve relative to that root.
- **Include `go.sum`** if your module has dependencies.
- **Dependencies must resolve in the sandbox.** `GOPATH` and `GOCACHE` point
  into `$TEST_TMPDIR`, so the module cache starts empty on every run. Either
  allow network access so `go list` can download modules, or run
  `go mod vendor` and add `vendor/` (including `vendor/modules.txt`) to `srcs`.
  go-borrow itself vendors `gorilla/mux`. On remote execution or with a
  network-blocking sandbox, vendoring is the reliable option.
- **Files from external repositories are skipped.** Entries in `srcs` whose
  runfiles path starts with `../` (files in other Bazel repositories) are not
  copied. Only files in your main repository are materialized.
- **Exclude Bazel's convenience symlinks** (`bazel-*`) from root-level globs, as
  in the example above. Otherwise, a `**/*.go` glob can match files under
  `bazel-bin` and break the copy step.
- **Globs don't cross package boundaries.** If your Go packages have their own
  `BUILD.bazel` files, a root `glob` can't see their sources. Export a
  `filegroup` from each package and aggregate them, as go-borrow does in its
  [root `BUILD.bazel`](#this-repositorys-self-check):

    ```starlark title="pkg/api/BUILD.bazel"
    filegroup(
        name = "srcs",
        srcs = glob(["*.go", "*.toml", "*.yaml"], allow_empty = True),
        visibility = ["//visibility:public"],
    )
    ```

    ```starlark title="BUILD.bazel"
    filegroup(
        name = "workspace_srcs",
        srcs = [
            "go.mod",
            "go.sum",
            "//pkg/api:srcs",
            "//pkg/store:srcs",
            "//.borrow:srcs",
        ],
    )
    ```

## `go_borrow_test` reference

```starlark
go_borrow_test(
    name,
    packages = ["./..."],
    srcs = [],
    schemas = [],
    strict_drops = False,
    extra_args = [],
    **kwargs,
)
```

| Attribute | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `name` | name | *required* | Target name. |
| `packages` | list of strings | `["./..."]` | Go package patterns to check, relative to the materialized workspace root. Passed to the CLI as positional arguments. |
| `srcs` | list of labels | `[]` | Files to copy into the test workspace at their repository-relative paths: `go.mod`, `go.sum`, `*.go`, `vendor/`, and any `*.borrow.{toml,yaml,yml}` or `.borrow/` schemas to [auto-discover](cli.md#schema-discovery). Any file type is accepted. |
| `schemas` | list of labels | `[]` | Schema files passed as explicit `-schema` flags, one per file. They are read from runfiles, not copied. Labels in other repositories work here. |
| `strict_drops` | bool | `False` | Pass `-strict-drops` to enable `E008` leak checking. |
| `extra_args` | list of strings | `[]` | Extra CLI flags, inserted after the generated flags and before the package patterns, for example `["-check-schema"]` or `["-no-auto-schema"]`. |
| `**kwargs` | | | Standard test attributes: `size`, `timeout`, `tags`, `flaky`, `shard_count`, `env`, `visibility`, and others. |

The rule always runs the go-borrow binary built from `@go_borrow//cmd/go-borrow`
and the Go tool from `@rules_go//go`. You cannot override either.

### What the test runs

The rule writes a `<name>_runner.sh` script. For this target:

```starlark
go_borrow_test(
    name = "borrow_test",
    packages = ["./service/...", "./handlers/..."],
    srcs = [":workspace_srcs"],
    schemas = ["//ci:borrow_overrides"],
    strict_drops = True,
    extra_args = ["-no-auto-schema"],
)
```

the script runs, in effect:

```bash
export GOCACHE="$TEST_TMPDIR/gocache"
export GOPATH="$TEST_TMPDIR/gopath"
export GO_BORROW_GO_BIN="<runfiles>/<@rules_go//go>"

# copy each file in srcs to $TEST_TMPDIR/workspace/<path>, dereferencing symlinks

exec go-borrow \
  -dir "$TEST_TMPDIR/workspace" \
  -strict-drops \
  -schema "<runfiles>/ci/overrides.borrow.toml" \
  -no-auto-schema \
  ./service/... ./handlers/...
```

Arguments always appear in this order: `-dir`, `-strict-drops`, each
`-schema`, `extra_args`, then `packages`. The test passes if go-borrow exits `0`.
It fails on `1` (error diagnostics) or `2` (configuration or load errors). The
checker's stderr, including every diagnostic, goes to the test log:

```console
$ bazel test //:borrow_test
FAIL: //:borrow_test (Exit 1) (see .../testlogs/borrow_test/test.log)

$ cat bazel-testlogs/borrow_test/test.log
Executing tests from //:borrow_test
-----------------------------------------------------------------------------
/.../sandbox/.../workspace/store/store.go:7:2: error[E008]: owned resource "f" must be closed, dropped, moved, or returned on every exit path
```

Positions point into the sandbox copy. The path after `workspace/` is your
repository-relative path. The repository's `.bazelrc` sets
`test --test_output=errors`, which prints failing logs inline.

!!! note "Cold caches"
    Each run starts with an empty `GOCACHE`, so `go list -export` recompiles
    the standard library and dependencies. A medium-sized module takes tens of
    seconds. Bazel caches a passing result until an input changes.

### Recipes

=== "Leak checking"

    ```starlark
    go_borrow_test(
        name = "borrow_test",
        srcs = [":workspace_srcs"],
        strict_drops = True,
    )
    ```

=== "Schema validation"

    ```starlark
    go_borrow_test(
        name = "check_schema_test",
        srcs = [":workspace_srcs"],
        extra_args = ["-check-schema"],
    )
    ```

=== "One subtree, extra schemas"

    ```starlark
    go_borrow_test(
        name = "payments_borrow_test",
        packages = ["./payments/..."],
        srcs = [":workspace_srcs"],
        schemas = ["//third_party/borrow:schemas"],
        strict_drops = True,
        size = "large",
    )
    ```

=== "Producer contracts only"

    ```starlark
    go_borrow_test(
        name = "producer_only_borrow_test",
        srcs = [":workspace_srcs"],
        extra_args = ["-no-auto-schema"],
    )
    ```

## This repository's self-check

go-borrow checks its own code with `go_borrow_test`. The root
[`BUILD.bazel`](https://github.com/uhvesta/go-borrow/blob/main/BUILD.bazel)
defines `//:workspace_srcs`, a `filegroup` that aggregates `go.mod`, `go.sum`,
and a `:srcs` filegroup from every Go package, `examples/webapi/.borrow`, and
`vendor`. The test targets use it as `srcs`:

| Target | What it runs |
| :--- | :--- |
| `//:self_borrow_test` | `go-borrow -strict-drops` with `examples/webapi/.borrow/` schemas over `./own/...`, `./schema/...`, `./ir/...`, `./borrowck/...`, `./loader/...`, `./analyzer/...`, `./cmd/...`, `./examples/...`. |
| `//:check_schema_test` | The same packages and schemas with `-check-schema`, so any stale or unresolved schema entry (`E016`) fails the build. |
| `//examples/webapi:webapi_borrow_test` | `go-borrow -strict-drops ./examples/webapi/...` under the example's strict policy. |
| `//:checker_test` | A regular `go_test` (`checker_test.go`) that drives the loader, IR builder, and checker against fixtures. |

```console
$ bazel test //:self_borrow_test //:check_schema_test //examples/webapi:webapi_borrow_test
//:check_schema_test                                            PASSED in 23.4s
//:self_borrow_test                                             PASSED in 23.9s
//examples/webapi:webapi_borrow_test                            PASSED in 21.1s

Executed 3 out of 3 tests: 3 tests pass.
```

All of them run as part of `bazel test //...`. Other useful targets:

```bash
bazel build //cmd/go-borrow           # CLI at bazel-bin/cmd/go-borrow/go-borrow_/go-borrow
bazel run //examples/demo             # runnable demo
bazel run //examples/webapi:server    # web API example on :8080
```

!!! tip "Adding a package to this repository"
    Give the new package a `srcs` filegroup and add it to `//:workspace_srcs`.
    Otherwise, the self-check test can't see its files.

## Bazel without the rule

`go_borrow_test` is a thin wrapper. To run the checker another way, such as from
a `sh_test` or a CI step after `bazel build`, build `//cmd/go-borrow` (or
`@go_borrow//cmd/go-borrow`) and set `GO_BORROW_GO_BIN` to a Go binary. See
the [CLI environment variables](cli.md#environment).
