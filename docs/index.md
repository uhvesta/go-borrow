# go-borrow

!!! warning
    This is an experiment, not a tool you should adopt. The checker has known gaps and will miss real bugs. Even with no gaps, it wouldn't be worth using: in Rust, borrow checking pays for itself because it lets the compiler drop the garbage collector and runtime checks. Go still has its GC and runtime, so you get none of that performance. What's left is a partial correctness guarantee, and that doesn't justify the extra annotations and friction.

**go-borrow** is a static ownership and borrow checker for standard Go. It adds
Rust-style move semantics, aliasing-XOR-mutability, and lifetime checks to
ordinary Go code. There is no compiler fork, no new syntax, and no runtime cost.
Your code still builds with `go build`. go-borrow runs as a separate analysis
pass (CLI or Bazel test) and reports violations as diagnostics.

It checks two kinds of code:

- **Code that opts in** through the small generic [`own`](ownership-api.md) package
  (`own.Own[T]`, `own.Ref[T]`, `own.Mut[T]`, `own.Shared[T]`, `own.Mutex[T]`, `own.RWMutex[T]`).
- **Unmodified standard library and third-party code**, described by
  [schemas](schemas.md) (`.borrow.toml` / `.borrow.yaml`). `*os.File`,
  `bytes.Buffer`, `*sql.Rows`, `net.Conn`, and friends are covered by default.

[:material-play: Try it in the playground](playground.md){ .md-button .md-button--primary }
[Get started](getting-started.md){ .md-button }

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

Reusing a `bytes.Buffer` across a loop to avoid allocations is standard Go—and a
classic source of silent data corruption. `buf.Bytes()` returns a slice aliasing
`buf`'s internal array, so appending `buf.Bytes()` into `frames` means every
subsequent `buf.Reset()` overwrites every earlier frame in `frames`. The bundled
stdlib schema declares that `Bytes()` borrows from `buf`, so go-borrow catches
the bug statically:

=== "Rejected"

    ```go
    func encodeBatch(records []Record) [][]byte {
        var buf bytes.Buffer
        frames := make([][]byte, 0, len(records))
        for _, rec := range records {
            buf.Reset()                      // error[E004]: cannot mutate "buf" while it is borrowed
            _ = json.NewEncoder(&buf).Encode(rec)
            frames = append(frames, buf.Bytes()) // borrows from `buf`; kept live in `frames`
        }
        return frames // error[E007]: cannot return borrow of local variable "buf"
    }
    ```

=== "Revised"

    ```go
    func encodeBatch(records []Record) [][]byte {
        var buf bytes.Buffer
        frames := make([][]byte, 0, len(records))
        for _, rec := range records {
            buf.Reset()
            _ = json.NewEncoder(&buf).Encode(rec)
            // Clone breaks the borrow immediately so each frame owns its bytes
            // while still reusing `buf` across iterations.
            frames = append(frames, bytes.Clone(buf.Bytes()))
        }
        return frames
    }
    ```

And for shared mutable state across goroutines, go-borrow rejects unsynchronized
mutations on raw pointers (`E009`) and guides you to data-owning locks:

=== "Rejected"

    ```go
    c := &Counter{}
    for i := 0; i < 4; i++ {
        go func() {
            c.Hits++ // error[E009]: cannot mutate unowned pointer "c" in goroutine while still used after spawn
        }()
    }
    ```

=== "Revised"

    ```go
    c := own.NewMutex(Counter{})
    for i := 0; i < 4; i++ {
        h := c.Clone()
        go func() {
            h.WithLock(func(g own.Mut[Counter]) {
                own.WithMutDo(g, func(ctr *Counter) { ctr.Hits++ })
            })
        }()
    }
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
