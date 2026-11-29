# Getting started

This page takes you from nothing to a real borrow-checker diagnostic in a few
minutes. You will install the CLI, write a small program with the
[`own`](ownership-api.md) package, watch go-borrow reject it, fix it, and
explore the bundled examples.

## Prerequisites

| Requirement | Why |
| :--- | :--- |
| **Go 1.27.4 or newer** | `go.mod` declares `go 1.27.4`. With the default `GOTOOLCHAIN=auto`, Go 1.21 and newer download the required toolchain automatically. |
| **`go` on `PATH` when the checker runs** | go-borrow loads packages by running `go list -deps -json -export`. To use a specific `go` binary, set `GO_BORROW_GO_BIN` (the [Bazel rule](bazel.md) sets it for you). |
| **Bazel 9.3.3** *(optional)* | Needed only for the hermetic [Bazel workflow](bazel.md). The repository pins the version in `.bazelversion`. Use [Bazelisk](https://github.com/bazelbuild/bazelisk). |

## Install the CLI

=== "go install"

    ```bash
    go install github.com/uhvesta/go-borrow/cmd/go-borrow@latest
    ```

    This installs `go-borrow` into `$(go env GOBIN)` or `$(go env GOPATH)/bin`.
    The project has no tagged releases yet, so `@latest` resolves to a
    pseudo-version of `main`.

=== "From a clone (Go)"

    ```bash
    git clone https://github.com/uhvesta/go-borrow.git
    cd go-borrow
    go build -o go-borrow ./cmd/go-borrow
    ```

=== "From a clone (Bazel)"

    ```bash
    git clone https://github.com/uhvesta/go-borrow.git
    cd go-borrow
    bazel build //cmd/go-borrow
    ./bazel-bin/cmd/go-borrow/go-borrow_/go-borrow -h
    ```

Confirm the install:

```console
$ go-borrow -h
Usage: go-borrow [flags] [packages...]

Static borrow checker for Go using generic ownership types and retroactive
TOML/YAML ownership schemas for stdlib and third-party libraries.

Flags:
  -check-schema
    	validate registered schemas against installed package types, functions, and methods
  -dir string
    	working directory for resolving Go packages and workspace schemas (default ".")
  ...
```

See the [CLI page](cli.md) for the full flag reference.

## Your first check

### 1. Create a module

```bash
mkdir hello && cd hello
go mod init example.com/hello
```

### 2. Write some code that breaks the rules

`main.go` owns an `Account`, takes a shared borrow and an exclusive borrow at
the same time, then reads it after giving ownership away:

```go title="main.go" linenums="1"
package main

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

type Account struct {
	Owner   string
	Balance int
}

// archive takes ownership of the account.
func archive(a own.Own[Account]) {
	fmt.Println("archived", a.Get().Owner)
}

func main() {
	acct := own.New(Account{Owner: "ada", Balance: 100})

	view := acct.Borrow()    // (1)!
	edit := acct.BorrowMut() // (2)!
	edit.Ptr().Balance += 50
	fmt.Println("balance:", view.Deref().Balance)

	archive(own.Move(acct)) // (3)!
	fmt.Println("owner:", acct.Get().Owner)
}
```

1. A shared, read-only borrow (`own.Ref[Account]`).
2. An exclusive, mutable borrow (`own.Mut[Account]`). `view` is used two
   lines later, so the borrows overlap.
3. `own.Move` transfers ownership into `archive`. `acct` is dead afterwards.

```bash
go mod tidy   # adds github.com/uhvesta/go-borrow to go.mod
go build ./...
```

It compiles. The Go compiler has no concept of ownership, and `own.*` types are
ordinary generics.

### 3. Run the checker

```console
$ go-borrow ./...
/home/you/hello/main.go:23:10: error[E003]: cannot borrow "acct" as mutable because it is also borrowed as immutable
  note: /home/you/hello/main.go:22:10: immutable borrow created here
  note: /home/you/hello/main.go:25:26: borrow later used here
/home/you/hello/main.go:28:24: error[E001]: use of moved value "acct"
  note: /home/you/hello/main.go:27:10: value own.Move() here
$ echo $?
1
```

Each diagnostic has an absolute `file:line:col` position, a stable code (see
[Diagnostics](diagnostics.md)), and notes that point to the borrow or move that
caused it. Diagnostics go to stderr. The exit status is `1` because errors were
reported.

### 4. Fix it

go-borrow uses **non-lexical lifetimes**: a borrow ends at its last use, not at
the end of the block. Moving the read of `view` above the mutable
borrow ends the shared borrow in time. Reading the owner *before* the move
fixes the second error:

```go title="main.go" linenums="19" hl_lines="5 10"
func main() {
	acct := own.New(Account{Owner: "ada", Balance: 100})

	view := acct.Borrow()
	fmt.Println("balance:", view.Deref().Balance) // last use of view

	edit := acct.BorrowMut()
	edit.Ptr().Balance += 50

	fmt.Println("owner:", acct.Get().Owner)
	archive(own.Move(acct))
}
```

```console
$ go-borrow ./...
$ echo $?
0
$ go run .
balance: 100
owner: ada
archived ada
```

No output and exit status `0` means the packages are clean.

### 5. Catch a leak in plain standard-library code

You don't need `own.*` to use go-borrow. A built-in schema describes
ownership for 30 standard-library packages, so `*os.File` is already known to
be a resource that must be closed. Add `store/store.go`:

```go title="store/store.go"
package store

import "os"

// FirstByte reads the first byte of a file.
func FirstByte(path string) (byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	buf := make([]byte, 1)
	if _, err := f.Read(buf); err != nil {
		return 0, err
	}
	return buf[0], nil
}
```

Leak checking (`E008`) is opt-in through `-strict-drops`:

```console
$ go-borrow ./...
$ go-borrow -strict-drops ./...
/home/you/hello/store/store.go:7:2: error[E008]: owned resource "f" must be closed, dropped, moved, or returned on every exit path
```

The `err != nil` branch passes: go-borrow knows `f` was never acquired on that
path. Add `defer f.Close()` after the error check, and the run is clean.

!!! tip "Make it the default"
    Instead of remembering `-strict-drops`, add a [policy](policies.md) in a
    `.borrow/` directory at your module root. A `mode = "strict"` policy turns
    on leak checking and several other checks for the paths you choose.

## Run the bundled examples

Clone the repository and run these from its root. Each command is shown with
both plain Go and Bazel.

### Demo

`examples/demo` is a runnable tour. It covers non-lexical lifetimes with
`examples/kvstore` and `bytes.Buffer`, file persistence with `defer Close()`,
moving ownership into an `own.Shared[T]` snapshot read by several goroutines,
and a simulated third-party connection pool annotated by its author-shipped
`pool.borrow.toml`.

=== "Go"

    ```bash
    go run ./examples/demo
    ```

=== "Bazel"

    ```bash
    bazel run //examples/demo
    ```

```text
=== 1. Non-Lexical Lifetimes (NLL) with kvstore & bytes.Buffer ===
Initial record: status=starting (v1), total=2
Updated record: status=ready (v2)

=== 2. File Persistence (os.Create / os.Open with defer Close) ===
Reloaded 2 records from /tmp/go-borrow-demo-4212816807/store.json

=== 3. Ownership Move into Shared Snapshot Across Goroutines ===
  [worker 3] service=billing (v1), status=ready (v2)
  [worker 2] service=billing (v1), status=ready (v2)
  [worker 1] service=billing (v1), status=ready (v2)

=== 4. Third-Party Pool with Retroactive pool.borrow.toml Schema ===
Connection buffer after exec 1: "SET service = 'billing'"
Query output: conn#1 result(SELECT status): 2 commands recorded
```

### Web API

`examples/webapi` is a CRUD JSON API built on `github.com/gorilla/mux`,
`database/sql` (backed by the pure-Go in-memory driver `memdb`), and `own.*`.
Its `.borrow/` directory holds consumer schemas for gorilla/mux and
`database/sql`, plus a `policy.borrow.toml`. The policy puts `service/` and
`handlers/` under `mode = "strict"` and disables checking for the audited
`memdb/` driver.

Check it, then start the server:

=== "Go"

    ```bash
    go-borrow ./examples/webapi/...        # strict policy is picked up from .borrow/
    go test ./examples/webapi/...          # httptest CRUD suite
    go run ./examples/webapi -addr :8080
    ```

=== "Bazel"

    ```bash
    bazel test //examples/webapi/...       # api_test + webapi_borrow_test
    bazel run //examples/webapi:server     # listens on :8080
    ```

Then, in another terminal:

```console
$ curl -s localhost:8080/health
{"status":"ok"}
$ curl -s -XPOST localhost:8080/api/tasks -d '{"title":"write docs"}'
{"id":1,"title":"write docs","done":false,"created_at":"2026-11-29T22:05:42Z"}
$ curl -s -XPUT localhost:8080/api/tasks/1 -d '{"title":"write docs","done":true}'
{"id":1,"title":"write docs","done":true,"created_at":"2026-11-29T22:05:42Z"}
$ curl -s -o /dev/null -w "%{http_code}\n" -XDELETE localhost:8080/api/tasks/1
204
```

Routes: `GET /health`, `GET /api/tasks`, `POST /api/tasks`, and
`GET`/`PUT`/`DELETE /api/tasks/{id}`.

### Check the whole repository

go-borrow checks itself, including every example, with leak checking enabled:

```bash
go-borrow -strict-drops ./...
```

## Next steps

- [Ownership API](ownership-api.md): every type and helper in the `own` package.
- [Schemas](schemas.md): describe ownership for packages you don't control.
- [Inline directives](inline-directives.md): annotate your own declarations with `//borrow:` comments.
- [Policies](policies.md): enforce strict mode per path and roll it out gradually.
- [Diagnostics](diagnostics.md): what each code `E001`–`E016` means and how to fix it.
- [Examples](examples.md): real bugs go-borrow prevents and workarounds for when it pushes back.
- [CLI reference](cli.md) and [Bazel rule](bazel.md): run go-borrow locally and in CI.
