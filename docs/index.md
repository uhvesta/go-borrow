# go-borrow

**go-borrow** is a static ownership and borrow checker for standard Go. It adds
Rust-style move semantics, aliasing-XOR-mutability, and lifetime checks to
ordinary Go code. There is no compiler fork, no new syntax, and no runtime cost.
Your code still builds with `go build`. go-borrow runs as a separate analysis
pass (CLI or Bazel test) and reports violations as diagnostics.

It checks two kinds of code:

- **Code that opts in** through the small generic [`own`](ownership-api.md) package
  (`own.Own[T]`, `own.Ref[T]`, `own.Mut[T]`, `own.Shared[T]`).
- **Unmodified standard library and third-party code**, described by
  [schemas](schemas.md) (`.borrow.toml` / `.borrow.yaml`). `*os.File`,
  `bytes.Buffer`, `*sql.Rows`, `net.Conn`, and friends are covered by default.

## Features

<div class="grid cards" markdown>

-   :material-arrow-right-bold-box-outline:{ .lg .middle } **Move semantics**

    ---

    Catches use-after-move, double-move, and moves inside loops, including
    use-after-`Close()` on stdlib resources.

    [:octicons-arrow-right-24: Ownership API](ownership-api.md)

-   :material-lock-outline:{ .lg .middle } **Aliasing XOR mutability**

    ---

    Shared and exclusive borrows with non-lexical lifetimes, tracked through
    structs, closures, and field projections.

    [:octicons-arrow-right-24: Examples](examples.md)

-   :material-file-document-outline:{ .lg .middle } **Schemas for any package**

    ---

    Describe ownership contracts for code you don't control. Library authors
    can ship them, and consumers can fill in the gaps.

    [:octicons-arrow-right-24: Schemas](schemas.md)

-   :material-tune-variant:{ .lg .middle } **Gradual rollout**

    ---

    Adopt go-borrow one package at a time with inline `//borrow:` directives,
    lint levels, allowlists, and `.borrow/` policies.

    [:octicons-arrow-right-24: Policies](policies.md)

-   :material-source-branch:{ .lg .middle } **Goroutine safety**

    ---

    Rejects non-`Shared` borrows that escape into goroutines and dangling
    borrows returned from functions.

    [:octicons-arrow-right-24: Diagnostics](diagnostics.md)

-   :material-cog-outline:{ .lg .middle } **CLI and Bazel**

    ---

    Run `go-borrow ./...` locally or in CI. Or wire it into `bazel test`
    with the `go_borrow_test` rule.

    [:octicons-arrow-right-24: CLI](cli.md) · [Bazel](bazel.md)

</div>

## A quick taste

`bytes.Buffer.Bytes()` returns a slice that aliases the buffer's internal
storage. Writing to the buffer while that slice is live causes silent
corruption. The bundled stdlib schema declares that `Bytes()` borrows from its
receiver, so go-borrow catches the bug in plain Go:

=== "Rejected"

    ```go
    var buf bytes.Buffer
    buf.WriteString("header:")
    view := buf.Bytes()        // borrows from `buf`
    buf.WriteString("payload") // error[E004]: cannot mutate `buf` while borrowed by `view`
    fmt.Println(string(view))  // `view` is still live here
    ```

=== "Accepted"

    ```go
    var buf bytes.Buffer
    buf.WriteString("header:")
    view := buf.Bytes()
    fmt.Println(string(view))  // last use of `view`: the borrow ends here
    buf.WriteString("payload") // OK
    ```

The same rules apply to values wrapped with the `own` package:

```go
a := own.New(42)
b := own.Move(a) // ownership moves to `b`
_ = a.Get()      // error[E001]: use of moved value `a`
_ = b.Get()
```

## Where to next

- **New here?** Start with [Getting started](getting-started.md) to install the
  CLI and run your first check.
- **Writing owned code?** Read the [Ownership API](ownership-api.md) guide.
- **Checking existing code?** See [Schemas](schemas.md) and
  [Inline directives](inline-directives.md).
- **Rolling out to a team?** See [Policies](policies.md).
- **Looking for patterns and workarounds?** Browse the [Examples](examples.md).
- **Got an error code?** Look it up in [Diagnostics](diagnostics.md).
