# Bazel

go-borrow integrates with Bazel (`rules_go` + Bzlmod) in two ways:

1. **`go_borrow_aspect` (recommended)** — defined in
   [`bzl/aspect.bzl`](https://github.com/uhvesta/go-borrow/blob/main/bzl/aspect.bzl).
   Enable borrow checking across every `go_library` and `go_binary` in your
   workspace with **one `.bazelrc` line** and zero per-package test targets.
   It reuses `rules_go`'s already-compiled `.x` export files and stdlib `.a`
   archives hermetically in manifest mode — no `go list`, no vendoring, and no
   cold `GOCACHE` rebuilds.
2. **`go_borrow_test`** — defined in
   [`bzl/go_borrow.bzl`](https://github.com/uhvesta/go-borrow/blob/main/bzl/go_borrow.bzl).
   A standalone test rule that copies a workspace into `$TEST_TMPDIR` and runs
   the CLI with `go list` (useful for `-check-schema` or workspaces that do not
   use `rules_go` library targets everywhere).

## Aspect mode (recommended)

### 1. Add `go_borrow` to `MODULE.bazel`

`go_borrow` is a Bzlmod module (version `0.1.0`, not yet on the Bazel Central
Registry). Pin it with `git_override` or `local_path_override`:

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
registers a Go `1.27.4` SDK. If your root module already uses `rules_go`,
Bazel picks the higher version and your own `go_sdk` registration takes
precedence (minimum Go 1.27.4).

### 2. Enable the aspect in `.bazelrc`

Add one line to `.bazelrc`:

```text title=".bazelrc"
build --aspects=@go_borrow//bzl:aspect.bzl%go_borrow_aspect --output_groups=+go_borrow
```

Then build normally:

```console
$ bazel build //...
```

Every main-repo `go_library` and `go_binary` target is borrow-checked in
parallel as part of the build. Any error diagnostic fails the build with
Rust-style inline source snippets:

```console
ERROR: //examples/aspect_fail:aspect_fail: Borrow-checking //examples/aspect_fail:aspect_fail failed: (Exit 1)
error[E001]: use of moved value "x"
  --> examples/aspect_fail/fail.go:16:14
   |
15 |     y := own.Move(x)
   |          ----------- value moved here
16 |     fmt.Println(x.Get(), y.Get())
   |                 ^^^^^^^ use of moved value "x"
   |
```

Because each package is checked in its own incremental Bazel action using
`rules_go`'s pre-compiled `.x` export archives, unchanged packages are cached
by Bazel and never re-run.

### Build flags

Configure `go_borrow_aspect` in `.bazelrc` or on the command line using its
built-in build settings (no `bazel_skylib` dependency required):

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--@go_borrow//bzl:strict_drops` | `false` | Report `E008` errors when `must_drop` resources exit scope without being dropped. |
| `--@go_borrow//bzl:consumer_schemas` | `@go_borrow//bzl:empty_schemas` | Label of a `filegroup` (or schema file) containing consumer workspace schemas and `[[policies]]` rules. |
| `--@go_borrow//bzl:schema_hub` | `@go_borrow_schemas//:all` | Schema hub target produced by the `go_borrow_schemas` module extension. |

Example `.bazelrc` with strict drop checking and workspace schemas:

```text title=".bazelrc"
build --aspects=@go_borrow//bzl:aspect.bzl%go_borrow_aspect --output_groups=+go_borrow
build --@go_borrow//bzl:strict_drops=true
build --@go_borrow//bzl:consumer_schemas=//.borrow:schemas
```

Where `.borrow/BUILD.bazel` exports your consumer schemas and policies:

```starlark title=".borrow/BUILD.bazel"
filegroup(
    name = "schemas",
    srcs = glob(["**/*.borrow.toml", "**/*.borrow.yaml", "**/*.borrow.yml"], allow_empty = True),
    visibility = ["//visibility:public"],
)
```

### Wiring third-party and author-shipped schemas

In aspect mode, schema resolution stays 100% hermetic without walking the
sandbox or invoking `go list`:

- **Tier 1 (stdlib):** Embedded inside the `go-borrow` binary — zero network
  fetches required.
- **Tier 2 (inline `//borrow:` directives):** Extracted automatically from
  target sources and any transitive dependency `.go` files containing
  `borrow:`.
- **Tier 3a (author-shipped schemas in `go_deps` modules):** `gazelle`'s
  `go_deps` already downloads third-party Go modules (including any
  `*.borrow.{toml,yaml,yml}` files shipped by library authors), though Gazelle
  does not expose those schema files as Bazel targets. Wire them into the
  `@go_borrow_schemas` hub using the `go_borrow_schemas.go_module` tag in
  `MODULE.bazel`:

    ```starlark title="MODULE.bazel"
    go_borrow_schemas = use_extension("@go_borrow//bzl:extensions.bzl", "go_borrow_schemas")

    # Symlink author-shipped schemas already downloaded by go_deps (no extra fetch):
    go_borrow_schemas.go_module(
        anchor = "@com_github_foo_bar//:BUILD.bazel",
        importpath = "github.com/foo/bar",
    )

    use_repo(go_borrow_schemas, "go_borrow_schemas")
    ```

    The hub repository rule walks `rctx.path(anchor).dirname` and symlinks any
    `borrow.{toml,yaml,yml}` or `*.borrow.{toml,yaml,yml}` files while
    preserving relative paths. They load in Tier 3 (producer-locked, scoped to
    `importpath`, with `[[policies]]` ignored).

- **Tier 3b (package-local schemas in your own repo):** Add a package's
  `*.borrow.{toml,yaml,yml}` file to its `go_library`'s `data` attribute:

    ```starlark title="pkg/pool/BUILD.bazel"
    go_library(
        name = "pool",
        srcs = ["pool.go"],
        data = ["pool.borrow.toml"],
        importpath = "example.com/app/pkg/pool",
    )
    ```

    The aspect discovers package-local `data` schemas on the target and
    propagates them across `deps` and `embed` automatically.

- **Community schema bundles (`archive` tag):** Fetch third-party community
  schema archives into `@go_borrow_schemas` using `go_borrow_schemas.archive`:

    ```starlark title="MODULE.bazel"
    go_borrow_schemas.archive(
        name = "community_schemas",
        urls = ["https://example.com/go-borrow-schemas-v1.tar.gz"],
        sha256 = "<sha256>",
        strip_prefix = "go-borrow-schemas-1.0.0",
    )
    ```

    Archive bundles load after producer locking as extra consumer schemas
    (cannot override Tiers 1–3, `[[policies]]` ignored, and can be refined by
    your `--@go_borrow//bzl:consumer_schemas` files).

### Running the aspect as a `bazel test` target

If you prefer invoking the aspect from `bazel test` instead of globally via
`.bazelrc`, use the thin `go_borrow_aspect_test` wrapper from
`@go_borrow//bzl:aspect.bzl`:

```starlark title="BUILD.bazel"
load("@go_borrow//bzl:aspect.bzl", "go_borrow_aspect_test")

go_borrow_aspect_test(
    name = "borrow_check_test",
    targets = [
        "//cmd/server",
        "//pkg/service",
    ],
)
```

Building or testing `//:borrow_check_test` runs `go_borrow_aspect` over every
listed target and its transitive main-repo `deps` and `embed` libraries.

---

## Standalone `go_borrow_test` rule

For workspaces that want to run `go-borrow` via `go list` (for example to run
`-check-schema` or check packages without `rules_go` targets),
[`bzl/go_borrow.bzl`](https://github.com/uhvesta/go-borrow/blob/main/bzl/go_borrow.bzl)
provides `go_borrow_test`.

### Quick example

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

### Requirements for `go_borrow_test`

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
  To avoid vendoring and cold `GOCACHE` rebuilds altogether, use
  [`go_borrow_aspect`](#aspect-mode-recommended) instead.
- **Files from external repositories are skipped.** Entries in `srcs` whose
  runfiles path starts with `../` are not copied.
- **Exclude Bazel's convenience symlinks** (`bazel-*`) from root-level globs.
- **Globs don't cross package boundaries.** Export a `:srcs` `filegroup` from
  each package and aggregate them in the root `BUILD.bazel`.

### `go_borrow_test` reference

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
| `packages` | list of strings | `["./..."]` | Go package patterns to check, relative to the materialized workspace root. |
| `srcs` | list of labels | `[]` | Files to copy into the test workspace at their repository-relative paths. |
| `schemas` | list of labels | `[]` | Schema files passed as explicit `-schema` flags, one per file. |
| `strict_drops` | bool | `False` | Pass `-strict-drops` to enable `E008` leak checking. |
| `extra_args` | list of strings | `[]` | Extra CLI flags, e.g. `["-check-schema"]` or `["-no-auto-schema"]`. |
| `**kwargs` | | | Standard test attributes: `size`, `timeout`, `tags`, `flaky`, `env`, etc. |

## This repository's self-check

go-borrow verifies itself with both the aspect and `go_borrow_test`:

```bash
# Run the hermetic aspect across every Go package in this repo:
bazel build --aspects=//bzl:aspect.bzl%go_borrow_aspect --output_groups=+go_borrow //...

# Verify the aspect rejects a deliberately buggy manual target:
bazel build --aspects=//bzl:aspect.bzl%go_borrow_aspect --output_groups=+go_borrow //examples/aspect_fail

# Run the full test suite (unit tests, aspect_self_borrow_test, self_borrow_test, check_schema_test):
bazel test //...
```

| Target | What it runs |
| :--- | :--- |
| `//:aspect_self_borrow_test` | `go_borrow_aspect_test` checking every Go library and binary target in the repo hermetically via `go_borrow_aspect`. |
| `//:self_borrow_test` | `go_borrow_test` (`-strict-drops`) with `examples/webapi/.borrow/` schemas via `go list`. |
| `//:check_schema_test` | The same packages and schemas with `-check-schema` (`E016`). |
| `//examples/webapi:webapi_borrow_test` | `go-borrow -strict-drops ./examples/webapi/...` under the example's strict policy. |
| `//:checker_test` | A `go_test` (`checker_test.go`) driving the loader, IR builder, and checker against fixtures. |
