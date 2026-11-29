# Inline directives

A `//borrow:` directive is a contract written in a declaration's doc comment, next to the code it describes. Directives use the same model as [schemas](schemas.md) (types, functions, methods, and modes) in a compact one-line syntax. Library authors can ship contracts with their source, without a separate schema file.

```go
//borrow:owned must_drop drop=Close
type Conn struct{ /* ... */ }

//borrow:recv=ref returns=ref:receiver
func (c *Conn) Buffer() []byte { return c.buf }
```

---

## Grammar

```text
directive  = "//" { " " | "\t" } "borrow:" token { whitespace token }
```

- The directive must be in the **doc comment** directly attached to the declaration. A comment inside a function body, or one separated from the declaration by a blank line, is not read.
- `//borrow:` and `// borrow:` are both accepted.
- Tokens are separated by whitespace. **Values cannot contain spaces**, so write `params=ref,mut`, not `params=ref, mut`.
- Several directive lines in one comment group are concatenated into one token list.
- Any parse error (an unknown token, an invalid mode, a duplicate mode) fails registry construction, and the tool exits with status 2.

### Type directives

Put a type directive on a `type` declaration:

| Token | Meaning |
| :--- | :--- |
| `owned`, `copy`, `shared` | The type's mode. **Required**, exactly once. |
| `mode=owned` / `mode=copy` / `mode=shared` | Long form of the above. |
| `must_drop` / `must_drop=<bool>` | The value must be released on every path (E008 under `-strict-drops`). Any `strconv.ParseBool` value works: `true`, `false`, `1`, `0`, and so on. |
| `drop=A,B` / `drop_methods=A,B` | Methods that count as a drop. |

```go
//borrow:owned must_drop drop=Commit,Rollback
type Tx struct{ /* ... */ }

//borrow:shared
type Pool struct{ /* ... */ }
```

In a grouped declaration, put the directive on each spec:

```go
type (
	//borrow:owned must_drop drop=Release
	Lease struct{ /* ... */ }

	//borrow:copy
	LeaseID string
)
```

A directive on a `type ( ... )` group with more than one spec is an error, because it is ambiguous.

### Function and method directives

A function or method directive takes `key=value` tokens only:

| Key | Value | Meaning |
| :--- | :--- | :--- |
| `recv=` / `receiver=` | `ref` \| `mut` \| `move` \| `copy` | The receiver mode. Valid **on methods only**. |
| `params=` | `m1,m2,...` | One mode per parameter: `owned`, `copy`, `shared`, `ref`, `mut`, or `move`. A trailing `...` on the **last** item marks it variadic: `params=copy,ref...`. |
| `returns=` | `r1,r2,...` | One entry per result. Each entry is `mode`, `mode:receiver`, or `mode:param:N`. |

```go
//borrow:recv=mut params=ref
func (b *Buf) Append(src []byte) { /* ... */ }

//borrow:recv=move
func (t *Tx) Commit() error { /* ... */ }

//borrow:params=copy returns=owned,copy
func Open(name string) (*Conn, error) { /* ... */ }

//borrow:recv=mut params=ref...
func (r *Router) Use(mw ...Middleware) { /* ... */ }
```

The checker derives the symbol from the declaration. Functions are named `Name`. Methods are named `(*T).M` or `(T).M`, depending on the receiver. Generic type parameters are stripped (`func (s *Set[K]) Add` becomes `(*Set).Add`).

!!! note "Directives cannot express everything a schema can"
    Directives have no syntax for `escapes`, `lifetime`, or `doc`. To declare that a parameter escapes, use a schema file.

---

## Return origins ("named lifetimes")

The `:origin` suffix on a `returns=` entry states **which input a returned borrow comes from**. It is the go-borrow equivalent of a Rust lifetime annotation such as `fn pick<'a>(a: &'a T, b: &T) -> &'a T`. It is written as a `borrows_from` origin, not a lifetime name:

| Syntax | Meaning |
| :--- | :--- |
| `returns=ref:receiver` | The result borrows from the receiver (methods only). |
| `returns=ref:param:N` | The result borrows from parameter `N`, counting from zero. |
| `returns=mut:param:N` | The same, for an exclusive borrow. |

Origins are allowed only on `ref` and `mut` results. `param:N` requires `params=` with at least `N+1` entries, since the directive is validated like a schema.

Without an origin, the checker is conservative: a function that returns a `Ref` or `Mut` is assumed to borrow from **every** borrowed argument:

```go
func PickFirst(a, b own.Ref[string]) own.Ref[string] { return a }

x, y := own.New("x"), own.New("y")
r := PickFirst(x.Borrow(), y.Borrow())
y.Set("changed") // E004: r is assumed to borrow from y as well
_ = r.Deref()
```

The directive narrows the origin:

```go
//borrow:params=ref,ref returns=ref:param:0
func PickFirst(a, b own.Ref[string]) own.Ref[string] { return a }

r := PickFirst(x.Borrow(), y.Borrow())
y.Set("changed") // OK: r borrows only from x
_ = r.Deref()
```

The checker also **verifies** the declared origin against the body. If `PickFirst` returned `b`, the function would report E007:

```text
error[E007]: returned borrow originates from parameter "b", violating declared borrows_from origin "a"
```

Other shapes:

```go
//borrow:recv=ref returns=ref:receiver
func (c *Cache) View() own.Ref[Index] { /* ... */ }

//borrow:params=mut,copy returns=mut:param:0,copy
func Window(buf own.Mut[[]byte], n int) (own.Mut[[]byte], int) { /* ... */ }
```

---

## How directives fit with schemas

Each directive becomes a schema entry, validated by the same rules as a schema file, and merged into the registry as **tier 2**: after the built-in stdlib schema and before any schema file. Directives in dependencies load first, then directives in the packages being checked. Each records its origin as `inline //borrow: at file:line`, which appears in error messages.

Tier 2 is **producer-locked**, like the stdlib and author-shipped schemas. As a result:

- A consumer's workspace `.borrow/` files and `-schema` flags **cannot override** a symbol that has an inline directive. Trying to is a load error naming the directive's location.
- A symbol may be declared both inline and in an author-shipped schema file in the same package directory (tier 3). The schema file loads later and replaces the whole entry. Choose one place per symbol.
- `-check-schema` (E016) checks the declared `params` and `returns` counts against the real signature, for directives as well as files.

See [Schemas: precedence and producer authority](schemas.md#precedence-and-producer-authority) for the full tier table.

---

## Interaction with the `inline_directives` policy

Directives are producer-locked contracts inside source code, so a consumer may want to restrict them. The `[[policies]]` table controls this per package. Each directive in a matched package is checked against these keys:

| Key | Meaning |
| :--- | :--- |
| `inline_directives` | `allow`, `warn`, `deny`, or `forbid` |
| `allow_inline_directives` | Patterns of directives that are permitted despite `warn`/`deny` |
| `expect_inline_directives` | Like `allow`, and also warns when a listed directive no longer exists |

| Level | Effect on a directive that is not allowlisted |
| :--- | :--- |
| `allow` | None. This is the default in `standard` mode. |
| `warn` | E015 warning. |
| `deny` | E015 error. This is the default in `mode = "strict"`. |
| `forbid` | E015 error for **every** directive. Allowlists are ignored, and a more specific policy cannot lower the level again. |

Allowlist patterns match a declaration's symbol:

- an exact symbol: `PickFirst`, `(*Conn).Buffer`
- a `path.Match` glob: `New*`, `(*Conn).*`. A leading `(*` is matched literally, not as a glob.
- the special pattern `lifetime`

`lifetime` allows **pure lifetime directives**: function or method directives that only restate what the Go signature implies and add return origins. A directive qualifies when all of these hold:

- every `ref`/`mut` result has an origin, there is at least one origin, and no non-borrow result has one
- methods give an explicit `recv=`
- `params=` is present, and both its count and the `returns=` count match the signature
- every mode matches its Go type exactly:

    | Go type | Required mode |
    | :--- | :--- |
    | basic types (except `unsafe.Pointer`), `error` | `copy` |
    | `own.Ref[T]` | `ref` |
    | `own.Mut[T]` | `mut` |
    | `own.Own[T]` by value | `move` (param/receiver) or `owned` (result) |
    | `own.Shared[T]`, `*own.Shared[T]` | `shared` or `ref` |
    | `*own.Own[T]` | `move`, as a receiver only |

The `PickFirst` directive above qualifies. A strict codebase can keep lifetime annotations inline and move every other contract into reviewed schema files:

=== "TOML"

    ```toml
    [[policies]]
    paths = ["github.com/acme/app/**"]
    mode = "strict"                         # inline_directives defaults to "deny"
    allow_inline_directives = ["lifetime"]
    expect_inline_directives = ["(*Conn).Buffer"]
    ```

=== "YAML"

    ```yaml
    policies:
      - paths: ["github.com/acme/app/**"]
        mode: strict                        # inline_directives defaults to "deny"
        allow_inline_directives: [lifetime]
        expect_inline_directives: ["(*Conn).Buffer"]
    ```

A denied directive is reported like this:

```text
error[E015]: inline //borrow: directive on method "(*Conn).Exec" is denied by policy for package "github.com/acme/app/db"; move the contract to a workspace .borrow schema or allowlist "(*Conn).Exec" in [[policies]]
```

See [Policies](policies.md) for path matching, modes, and the other policy keys, and [Diagnostics](diagnostics.md) for E015.
