# Retroactive schemas

A **schema** gives ownership contracts to Go code you don't control, such as the standard library, third-party modules, or your own packages, without changing that code. It declares which types are owned resources, which must be dropped, and how each function or method treats its receiver, arguments, and return values. The checker enforces those contracts at every call site.

Schemas are written in **TOML** or **YAML**. The formats are equivalent and can be mixed.

---

## File naming and discovery

A file is loaded as a schema when its name matches one of these:

| Name | Example |
| :--- | :--- |
| `borrow.toml`, `borrow.yaml`, `borrow.yml` | `borrow.toml` |
| `*.borrow.toml`, `*.borrow.yaml`, `*.borrow.yml` | `pgx.borrow.toml`, `policy.borrow.yaml` |

The extension selects the parser. Files passed explicitly with an unrecognized extension are content-sniffed. Files in a directory load in sorted path order.

Where `go-borrow` looks for schemas:

| Source | Location | Recursive |
| :--- | :--- | :--- |
| Built-in | The stdlib schema embedded in the binary | n/a |
| Author-shipped | Each dependency's package directory, and each target package's directory | No |
| Workspace root | The main module root containing `-dir` (the nearest `go.mod` ancestor) | No |
| Workspace `.borrow/` | `<root>/.borrow/` | Yes |
| Nested `.borrow/` | `.borrow/` directories on the path from the root down to each package, applied only to that package and its descendants | Yes |
| `-schema PATH` | A file, or a directory (loaded recursively). Repeatable, applied in the order given. | Yes |

`-no-auto-schema` disables workspace discovery (the root, `.borrow/`, and nested `.borrow/` directories). Built-in, author-shipped, and `-schema` sources still load. See [CLI](cli.md).

```text
myservice/
├── go.mod
├── borrow.toml                  # workspace root: applies to every package
├── .borrow/
│   ├── pgx.borrow.toml          # workspace .borrow/: applies to every package
│   └── policy.borrow.yaml
└── internal/
    └── billing/
        ├── .borrow/
        │   └── stripe.borrow.toml   # nested: applies to internal/billing/... only
        └── billing.go
```

---

## Grammar

A schema document has four top-level keys. Any other key is a load error.

| Key | Type | Meaning |
| :--- | :--- | :--- |
| `version` | string | Must be `"1"`. TOML also accepts the integer `1`. |
| `includes` | array of strings | Other schema files to load first. See [Includes](#includes). |
| `packages` | table | Contracts keyed by import path. |
| `policies` | array of tables | Package-scoped enforcement levels. See [Policies](policies.md). |

Each `packages."<import path>"` entry can contain `types`, `functions`, and `methods`. It must contain at least one entry, and the import path must not be empty.

=== "TOML"

    ```toml
    version = "1"

    [packages."github.com/acme/pool".types.Conn]
    mode = "owned"
    must_drop = true
    drop_methods = ["Release"]
    doc = "A leased connection; must be released."

    [packages."github.com/acme/pool".functions.NewPool]
    params = ["copy"]
    returns = ["shared"]

    [packages."github.com/acme/pool".methods."(*Conn).Buffer"]
    receiver = "ref"
    returns = [{ mode = "ref", borrows_from = "receiver" }]
    ```

=== "YAML"

    ```yaml
    version: "1"
    packages:
      github.com/acme/pool:
        types:
          Conn:
            mode: owned
            must_drop: true
            drop_methods: [Release]
            doc: A leased connection; must be released.
        functions:
          NewPool:
            params: [copy]
            returns: [shared]
        methods:
          "(*Conn).Buffer":
            receiver: ref
            returns:
              - { mode: ref, borrows_from: receiver }
    ```

### Modes

| Mode | Valid on | Meaning |
| :--- | :--- | :--- |
| `owned` | types, returns, params | A unique owner. Assigning or passing it moves it; use after a move is E001. As a return mode, the result is a fresh owned binding. |
| `copy` | types, receivers, params, returns | No ownership tracking. Plain value semantics. |
| `shared` | types, returns, params | Freely aliasable and safe to send to goroutines (mutexes, clients, pools). |
| `ref` | receivers, params, returns | A shared borrow for the duration of the call. The argument is **read**: E005 if it is mutably borrowed. |
| `mut` | receivers, params, returns | An exclusive borrow for the duration of the call. The argument is **written**: E003/E004 if any other loan is live. |
| `move` | receivers, params | The call consumes the argument. Later use is E001. If the method is a drop method, the call is a drop instead. |

The validator accepts all six modes in every position. The table lists where each mode is meaningful. On a **type**, `move` behaves like `copy`. Use `owned` for move-only types.

When a call needs several borrows and at least one is `mut`, all of them are held at once. For example, with `(*Buf).Dual` declared as `params = ["mut", "ref"]`, the call `Dual(buf, buf)` is E003.

### Types

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `mode` | string | **Required.** `owned`, `copy`, or `shared` in practice. |
| `must_drop` | bool | The value must be released on every path. A leak is E008 under `-strict-drops`. |
| `drop_methods` | array of strings | Methods that count as a drop. Calling one of them consumes the value. |
| `doc` | string | Free text. |

Independently of `drop_methods`, a `Close` or `Stop` method declared with `receiver = "move"` also counts as a drop.

### Functions

`functions.<Name>` describes a package-level function. It accepts `params`, `returns`, and `doc`. A function must **not** declare a `receiver`.

### Methods

`methods."<key>"` describes a method. It accepts `receiver`, `params`, `returns`, and `doc`.

The method key names the receiver type and the method:

| Key | Receiver |
| :--- | :--- |
| `"(*Conn).Query"` | pointer receiver |
| `"(Conn).Query"` | value receiver, or an interface method such as `"(Closer).Close"` |

The two spellings name the same method. Lookup tries the exact spelling first, then the other one. Declaring both spellings in one file is an error. When a later file uses the other spelling, it replaces the earlier entry. Always quote the key in both TOML and YAML, because the parentheses and `*` are not valid in bare keys.

### Params

`params` is an ordered array with one entry per Go parameter. Each entry is either a mode string or an inline table:

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `mode` | string | One of the modes above. |
| `escapes` | bool | The callee retains the argument beyond the call. Passing a `Ref`/`Mut` local is E009. Passing an owned place keeps its loan live until the end of the enclosing function, so a later mutation is E004. |
| `variadic` | bool | Marks a `...T` parameter. The spec applies to every extra argument. Only the last parameter may be variadic. |
| `lifetime` | string | Parsed and preserved, but **not used by the checker** today. Use `borrows_from` instead. |

Missing entries fall back to the kind derived from the Go type (`own.Own` is `move`, `own.Mut` is `mut`, `own.Ref` is `ref`), and otherwise to `copy`. The same fallback applies to an omitted `receiver`.

### Returns and `borrows_from`

`returns` is an ordered array with one entry per Go result. Each entry is a mode string or `{ mode, borrows_from }`.

`borrows_from` declares **where a returned borrow comes from**. It is allowed only on `ref` and `mut` returns:

| Value | Meaning |
| :--- | :--- |
| `"receiver"` | The result borrows from the receiver. Valid on methods only. |
| `"param:N"` | The result borrows from parameter `N` (zero-based). `params` must be declared, and `N` must be less than its length. |

At call sites, the returned borrow keeps the named origin's loan alive while the result is used. When the function itself is analyzed, the checker verifies the body. Returning a borrow from a different parameter is E007 (`returned borrow originates from parameter "b", violating declared borrows_from origin "a"`).

=== "TOML"

    ```toml
    [packages.io.functions.LimitReader]
    params = ["mut", "copy"]
    returns = [{ mode = "ref", borrows_from = "param:0" }]

    [packages.bytes.methods."(*Buffer).Bytes"]
    receiver = "ref"
    returns = [{ mode = "ref", borrows_from = "receiver" }]

    [packages."github.com/gorilla/mux".methods."(*Router).Use"]
    receiver = "mut"
    params = [{ mode = "ref", variadic = true }]
    ```

=== "YAML"

    ```yaml
    packages:
      io:
        functions:
          LimitReader:
            params: [mut, copy]
            returns:
              - { mode: ref, borrows_from: "param:0" }
      bytes:
        methods:
          "(*Buffer).Bytes":
            receiver: ref
            returns:
              - { mode: ref, borrows_from: receiver }
      github.com/gorilla/mux:
        methods:
          "(*Router).Use":
            receiver: mut
            params:
              - { mode: ref, variadic: true }
    ```

With `(*Buffer).Bytes` declared this way, the following is rejected:

```go
payload := buf.Bytes() // payload borrows from buf
buf.Reset()            // E004: mutate while borrowed
f.Write(payload)
```

Moving `buf.Reset()` below the last use of `payload` makes it legal (NLL).

### `doc`

Types, functions, and methods accept a free-text `doc` string. The checker ignores it. It is for readers of the schema.

### Includes

`includes` lists other schema files to load before the current one:

=== "TOML"

    ```toml
    version = "1"
    includes = ["vendor/*.borrow.toml", "../shared/pgx.borrow.toml"]
    ```

=== "YAML"

    ```yaml
    version: "1"
    includes:
      - vendor/*.borrow.toml
      - ../shared/pgx.borrow.toml
    ```

- Paths are resolved relative to the **including file's** directory.
- Globs (`*`, `?`, `[...]`) are expanded and sorted. A glob that matches nothing is silently empty. A literal path that does not exist is an error.
- Included files load **before** the including file, so the parent's entries win.
- Cycles are rejected with `include cycle detected`.
- Included files inherit the including file's tier: the same module scope and the same locking.

### Format notes

- **TOML**: the built-in, zero-dependency parser supports tables, arrays of tables, inline tables, arrays, strings, booleans, and integers.
- **YAML**: a YAML 1.2 subset covering block and flow collections, block scalars (`|` and `>` with `-`/`+` chomping), anchors (`&`), aliases (`*`), and merge keys (`<<`). The top level must be a mapping.

YAML anchors are useful for repeated method contracts:

```yaml
version: "1"
packages:
  github.com/acme/pool:
    methods:
      "(*Conn).Query": &readonly
        receiver: ref
      "(*Conn).Ping": *readonly
      "(*Conn).Stats": *readonly
```

---

## Splitting across files and merge semantics

Split a schema across any number of files, for example one per dependency plus one for [policies](policies.md). Loading merges them into one registry:

- Merging is **per symbol, with whole replacement**. If two files declare `methods."(*Conn).Query"` in the same package, the later entry replaces the earlier one entirely. Its fields are **not** merged.
- Different symbols in the same package combine. One file can declare `types.Conn` and another can declare `methods."(*Conn).Query"`.
- "Later" means later in load order. Tiers load in the order listed below, and files within a directory load in sorted path order.
- Replacing a symbol that a producer has locked is an error. See below.

---

## Precedence and producer authority

The registry is built in five tiers:

| Tier | Source | Locked |
| :--- | :--- | :--- |
| 1 | Embedded stdlib schema | yes |
| 2 | Inline [`//borrow:` directives](inline-directives.md), dependencies first, then target packages | yes |
| 3 | Author-shipped schema files: dependency package directories, then target package directories | yes |
| 4 | Consumer workspace schemas: the root, `.borrow/`, and nested `.borrow/` | no |
| 5 | `-schema` flags, in order | no |

After tiers 1–3 load, every symbol they define is **locked**. Producers are the authority on their own contracts:

- Tiers 4 and 5 **may add** contracts for symbols that nobody annotated, including new methods in stdlib packages that the built-in schema does not cover.
- Tiers 4 and 5 **may override** each other, and may define `[[policies]]`.
- Tiers 4 and 5 **may not** redefine a locked symbol. Trying to is a hard load error (exit 2):

    ```text
    loading schema file ".borrow/sql.borrow.toml": consumer schema cannot override producer-defined method database/sql.(*DB).Query (declared in …)
    ```

Author-shipped schemas (tier 3) are scoped to their own Go module. A dependency's schema may only annotate packages inside that module, and nested modules are excluded. Annotating a package outside it is an error ("dependency schema for module … cannot annotate …"). `[[policies]]` in author-shipped files are ignored, since policies belong to the consumer.

!!! example "Adding stdlib coverage from a consumer"
    `examples/webapi/.borrow/sql_ext.borrow.toml` adds `(*DB).QueryContext`, `(*DB).Exec`, `(*DB).BeginTx`, `(*Tx).QueryContext`, `(*Rows).Err`, and others to `database/sql`. These are legal because the built-in schema does not define them. Redefining `(*DB).Query`, which it defines, would fail.

---

## Validating schemas: `-check-schema` (E016)

Loading catches only structural errors: unknown keys, bad modes, bad `borrows_from`, and locked overrides. To check a schema **against the real Go code**, run:

```bash
go-borrow -check-schema ./...
```

This type-checks every package the schemas mention that is reachable from the targets. It reports problems as **E016** instead of running the borrow check:

| Problem | Message (abridged) |
| :--- | :--- |
| A package declared by a user schema is not in the build | `schema references unresolved package "…"` |
| The type does not exist | `schema for "pkg" references unresolved type "T"` |
| The type is an alias | `… targets a Go type alias (underlying "…"); annotate the concrete target type instead` |
| A `drop_methods` entry is not in the type's value or pointer method set | `… type "T" references unresolved drop_method "M"` |
| The function does not exist | `… references unresolved function "F"` |
| The method key is malformed | `… has malformed method key "…"` |
| The receiver type does not resolve | `… method "…" references unresolved receiver type "T"` |
| The method does not exist | `… references unresolved method "…"` |
| `params` count differs from the Go signature | `… declares N param(s), but installed signature has M` |
| The `variadic` flag disagrees with the signature | `… marks last param as variadic, but installed signature is not variadic` (or `omits variadic …`) |
| `returns` count differs from the Go signature | `… declares N return(s), but installed signature has M` |
| A consumer schema targets a promoted method that a producer locked | `consumer schema for … cannot override promoted producer-locked method …` |

Omitted `params` or `returns` are not compared. A `(T).M` key also matches pointer-receiver methods. Run `-check-schema` in CI whenever schemas or dependency versions change. See [Diagnostics](diagnostics.md).

To find external calls with **no** contract, run `-schema-coverage`. It lists each external symbol your code calls, marks it `contract` or `inferred`, and prints totals (`-json` is supported). See [CLI](cli.md).

---

## Built-in stdlib coverage

The binary embeds `schema/stdlib.borrow.toml`, with contracts for 30 packages:

`archive/tar`, `archive/zip`, `bufio`, `bytes`, `compress/gzip`, `context`, `crypto/tls`, `database/sql`, `encoding/csv`, `encoding/json`, `encoding/xml`, `fmt`, `hash`, `io`, `log/slog`, `maps`, `net`, `net/http`, `net/url`, `os`, `os/exec`, `path/filepath`, `regexp`, `slices`, `sort`, `strconv`, `strings`, `sync`, `sync/atomic`, `time`

**must_drop resources:**

| Type | Drop methods |
| :--- | :--- |
| `os.File` | `Close` |
| `io.Closer`, `io.ReadCloser`, `io.WriteCloser`, `io.ReadWriteCloser` | `Close` |
| `database/sql.Rows` | `Close` |
| `database/sql.Tx` | `Commit`, `Rollback` |
| `time.Timer`, `time.Ticker` | `Stop` |
| `net.Conn`, `net.Listener`, `net.PacketConn` | `Close` |
| `archive/zip.ReadCloser`, `archive/zip.Writer`, `archive/tar.Writer` | `Close` |
| `compress/gzip.Reader`, `compress/gzip.Writer` | `Close` |
| `crypto/tls.Conn` | `Close` |

**Shared types** (safe across goroutines): `net/http.Client`, `Server`, `ServeMux`; `sync.Mutex`, `RWMutex`, `WaitGroup`; `context.Context`; `database/sql.DB`; `net.Dialer`; `regexp.Regexp`; `log/slog.Logger`; and the `sync/atomic` `Bool`, `Int32`, `Int64`, `Uint32`, `Uint64`, `Value`, and `Pointer` types.

**Borrow-returning functions**, a sample:

| Symbol | Contract |
| :--- | :--- |
| `(*bytes.Buffer).Bytes` | `ref` borrowing from the receiver |
| `io.LimitReader` | `ref` borrowing from `param:0` |
| `slices.Compact` | `mut` borrowing from `param:0` |
| `(*regexp.Regexp).Find`, `FindAll` | `ref` borrowing from `param:0` |
| `os.Open` | returns `owned, copy` (the file must be closed) |
| `(*sql.Tx).Commit` | `receiver = "move"`: the transaction is consumed |

`net/http.Response` is `owned` but not `must_drop`. Closing `resp.Body` (an `io.ReadCloser`) is what counts.

Stdlib entries are locked. If you need a stdlib symbol that is missing, add it from a workspace `.borrow/` file. To contribute it upstream, edit `schema/stdlib.borrow.toml`.
