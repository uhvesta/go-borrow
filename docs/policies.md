# Policies

Policies set how strictly go-borrow checks each package. They live in the `[[policies]]` table of a workspace schema file (`borrow.toml`, `*.borrow.toml`, `.borrow/*.yaml`, and so on). Each rule selects packages by import-path glob and sets the mode, the severity, the strict-drop analysis, the forbidden-feature checks (E012–E014), and how inline directives are treated (E015).

Without any policy, every package is checked in `standard` mode at `error` severity. Add policies to tighten some packages, relax checks during a rollout, or exempt an audited boundary.

!!! info "Where policies may come from"
    Only **consumer** schemas can set policies:

    - Tier 4: the workspace root, `<root>/.borrow/`, and nested `.borrow/` directories.
    - Tier 5: explicit `-schema` paths.

    Policy tables in author-shipped schemas from dependency modules (Tier 3) are ignored. A dependency cannot relax or tighten your enforcement. See [Schemas](schemas.md) for the full tier model.

## Minimal example

=== "TOML"

    ```toml
    version = "1"

    [[policies]]
    paths = ["github.com/acme/app/core/**"]
    mode = "strict"
    forbid_reflect = true
    doc = "Core business logic: full ownership discipline."
    ```

=== "YAML"

    ```yaml
    version: "1"

    policies:
      - paths: ["github.com/acme/app/core/**"]
        mode: strict
        forbid_reflect: true
        doc: "Core business logic: full ownership discipline."
    ```

## Field reference

Only `paths` is required. An omitted field inherits its value from earlier rules (see [Rule ordering and merging](#rule-ordering-and-merging)). Unknown keys are rejected with `policies[i]: unknown key "k"`.

| Field | Type | Base value | Effect |
| --- | --- | --- | --- |
| `paths` | list of globs | **required** | Import paths this rule applies to. Must not be empty. See [Path globs](#path-globs). |
| `mode` | `"standard"` \| `"strict"` \| `"disabled"` | `standard` | Resets the policy to a preset, then applies this rule's other fields. See [Modes](#modes). |
| `severity` | `"error"` \| `"warning"` | `error` | `warning` downgrades every diagnostic in the package, so it no longer fails the run (exit 0). The exception is E015 under `forbid`. |
| `strict_drops` | bool | the CLI `-strict-drops` flag | Enables E008: owned `must_drop` resources must be released on every exit path. |
| `forbid_unsafe` | bool | `false` | Reports an `unsafe` import as E012. |
| `forbid_reflect` | bool | `false` | Reports a `reflect` import as E012. |
| `forbid_raw_pointers` | bool | `false` | Reports raw `*T` usage as E013. |
| `forbid_unannotated_imports` | bool | `false` | Reports an import that has no ownership schema as E014. |
| `allow_unannotated_imports` | list of globs | `[]` | Import paths exempt from E014. |
| `inline_directives` | `"allow"` \| `"warn"` \| `"deny"` \| `"forbid"` | `allow` | How inline `//borrow:` directives in the package are treated (E015). |
| `allow_inline_directives` | list of patterns | `[]` | Directive symbols permitted under `warn` / `deny`. |
| `expect_inline_directives` | list of patterns | `[]` | Directive symbols that are permitted **and must exist**. A stale entry is reported as a warning. |
| `doc` | string | — | Free-form rationale. Does not affect checking. |

Loading rejects these values and exits with code 2:

- an unknown `mode`, `severity` or `inline_directives` value;
- an empty `paths` list;
- `inline_directives = "forbid"` combined with `allow_inline_directives` or `expect_inline_directives` in the same rule.

## Modes

`mode` resets the policy to a preset before the rule's other fields apply.

| Field | `standard` | `strict` | `disabled` |
| --- | --- | --- | --- |
| Ownership and borrow checks (E001–E011) | on | on | **off** |
| `strict_drops` | CLI flag | `true` | — |
| `forbid_unsafe` | `false` | `true` | — |
| `forbid_reflect` | `false` | `false` | — |
| `forbid_raw_pointers` | `false` | `true` | — |
| `forbid_unannotated_imports` | `false` | `true` | — |
| `inline_directives` | `allow` | `deny` | — |
| `severity` | `error` | `error` | — |

`disabled` skips the package entirely. go-borrow builds no IR, runs no dataflow, and runs no policy or schema checks (E012–E016). Use it for audited low-level boundaries, such as a `database/sql/driver` implementation.

`strict` does not set `forbid_reflect`. Set it explicitly:

```toml
[[policies]]
paths = ["github.com/acme/app/core/**"]
mode = "strict"
forbid_reflect = true
```

## Path globs

`paths` entries match full import paths.

| Pattern | Matches |
| --- | --- |
| `**` | every package |
| `github.com/acme/app/**` | `github.com/acme/app` itself and every package below it |
| `**/internal` | any package whose last segment is `internal` |
| `github.com/acme/**/legacy` | `github.com/acme/legacy`, `github.com/acme/x/legacy`, `github.com/acme/x/y/legacy`, … |
| `github.com/acme/app/*` | direct children only (`*` matches exactly one segment, using `path.Match` rules) |
| `github.com/acme/app/core` | exactly that package |

`**` matches zero or more whole segments wherever it appears.

## Rule ordering and merging

go-borrow applies every matching rule in registration order. There is no "first match wins": later rules refine earlier ones.

Registration order follows the [schema tiers](schemas.md):

1. Workspace-root files (`borrow.toml`, `*.borrow.toml`, YAML equivalents).
2. Files in `<root>/.borrow/`, read recursively.
3. Nested `.borrow/` directories, from the top of the tree down. A nested `.borrow/` directory affects only packages inside its own subtree.
4. `-schema` paths, in command-line order.

Within a single file, included files register first and the including file registers last.

How a matching rule applies depends on whether it sets `mode`:

| Rule kind | Scalars | Lists (`allow_*`, `expect_*`) |
| --- | --- | --- |
| **Mode rule** (sets `mode`) | The policy resets to the mode's preset, then the rule's set fields apply. | Replaced by the rule's lists. |
| **Patch rule** (no `mode`) | Only the fields the rule sets change. | Appended and deduplicated. An explicit empty list `[]` clears the inherited list. |

Three cases override these rules:

!!! warning "`disabled` swallows patches"
    Once the effective mode is `disabled`, later patch rules have no effect. Only a later rule with an explicit `mode` re-enables checking.

!!! danger "`forbid` is sticky"
    Once a matching rule sets `inline_directives = "forbid"`, the level persists:

    - Later mode rules keep `forbid`, whatever their `inline_directives` value.
    - Patch rules cannot change the level.
    - The allow and expect lists are cleared and ignored.

    A later `disabled` rule still skips the package. If a later `strict` or `standard` rule re-enables checking, `forbid` returns with it. Use `forbid` for packages where no team may add inline contracts.

!!! note "Severity does not soften `forbid`"
    `severity = "warning"` downgrades every diagnostic except E015 under `forbid`, which always stays an error.

### Worked example

=== "TOML"

    ```toml
    version = "1"

    [[policies]]
    paths = ["github.com/acme/app/**"]
    mode = "strict"
    forbid_reflect = true

    [[policies]]
    paths = ["github.com/acme/app/service/**"]
    forbid_raw_pointers = false            # patch: keeps everything else strict
    allow_unannotated_imports = ["github.com/lib/pq"]

    [[policies]]
    paths = ["github.com/acme/app/service/billing"]
    allow_unannotated_imports = ["github.com/stripe/**"]  # appended to lib/pq

    [[policies]]
    paths = ["github.com/acme/app/internal/driver/**"]
    mode = "disabled"
    doc = "Audited driver boundary."
    ```

=== "YAML"

    ```yaml
    version: "1"

    policies:
      - paths: ["github.com/acme/app/**"]
        mode: strict
        forbid_reflect: true

      - paths: ["github.com/acme/app/service/**"]
        forbid_raw_pointers: false            # patch: keeps everything else strict
        allow_unannotated_imports: ["github.com/lib/pq"]

      - paths: ["github.com/acme/app/service/billing"]
        allow_unannotated_imports: ["github.com/stripe/**"]  # appended to lib/pq

      - paths: ["github.com/acme/app/internal/driver/**"]
        mode: disabled
        doc: "Audited driver boundary."
    ```

The effective policy for `github.com/acme/app/service/billing`:

- strict drops on;
- `unsafe` and `reflect` forbidden;
- raw pointers allowed;
- unannotated imports forbidden, except `github.com/lib/pq` and `github.com/stripe/**`;
- inline directives denied.

## Severity and rollout

Use `severity = "warning"` to adopt a stricter policy without breaking CI. Diagnostics appear in the output and in `-json`, but the run exits 0 unless another package produces an error.

Typical rollout for one package tree:

1. **Observe.** Apply `mode = "strict"` with `severity = "warning"`. Read the report and run `-schema-coverage` to see which external calls are still inferred.
2. **Contract.** Add schema entries for the dependencies that trigger E014, and fix or allowlist the E013 and E015 findings.
3. **Enforce.** Remove `severity = "warning"`. Regressions now fail CI.

=== "TOML"

    ```toml
    [[policies]]
    paths = ["github.com/acme/app/payments/**"]
    mode = "strict"
    severity = "warning"
    doc = "Strict rollout, phase 1: report only."
    ```

=== "YAML"

    ```yaml
    policies:
      - paths: ["github.com/acme/app/payments/**"]
        mode: strict
        severity: warning
        doc: "Strict rollout, phase 1: report only."
    ```

To relax one package to standard checking while its subtree stays strict, add a later rule with `mode = "standard"`. Use `mode = "disabled"` to turn checking off entirely.

## Inline directive levels

`inline_directives` sets how go-borrow treats `//borrow:` doc-comment directives in a package's own source. See [Inline directives](inline-directives.md) for the directive syntax.

| Level | Behavior |
| --- | --- |
| `allow` | Directives are merged into the registry silently. |
| `warn` | Every directive that is not allowlisted is reported as `warning[E015]`. |
| `deny` | Every directive that is not allowlisted is reported as `error[E015]`. This is the `strict` default. |
| `forbid` | Every directive is reported as `error[E015] … (inline_directives = "forbid" cannot be overridden)`. Allowlists are ignored and severity is never downgraded. |

Directives are merged into the registry at every level. E015 is a governance finding: it does not change how the code is borrow-checked.

## Allowlists and expectations

`allow_inline_directives` and `expect_inline_directives` take symbol patterns:

| Pattern | Matches |
| --- | --- |
| `PickFirst` | the function `PickFirst` or the type `PickFirst` |
| `(*Conn).Close` | the method `Close` on `*Conn` (written literally) |
| `(*Conn).*` | every pointer-receiver method of `Conn` |
| `Parse*` | every function or type whose name starts with `Parse` (`path.Match` rules) |
| `lifetime` | every *pure lifetime* directive (see below) |

**Expectations** also count as allowlist entries, and each must match a directive. An entry in `expect_inline_directives` that matches no directive in the package produces `warning[E015]: unfulfilled expect_inline_directives entry …` at the package clause. This keeps exemptions from going stale after a directive is removed.

### Pure lifetime directives

The `lifetime` entry permits function and method directives that only describe borrow lifetimes and match the Go signature. A directive qualifies when all of these hold:

- Every `ref` or `mut` return names its origin (`returns=ref:param:0`).
- The receiver mode, if any, is explicit.
- The params list covers the whole signature.
- Every mode is consistent with the Go type:
    - `own.Ref` → `ref`, and `own.Mut` → `mut`;
    - `own.Own` passed by value → a `move` parameter or an `owned` return;
    - `own.Shared` → `shared` or `ref`;
    - `copy` only for basic types and `error`.

Such a directive adds no capability the types do not already imply. It records only which input a returned borrow comes from. `allow_inline_directives = ["lifetime"]` lets teams write lifetime annotations inline. Ownership-changing contracts such as `owned`, `must_drop` and `escapes` must still go in a reviewed workspace schema.

## Import controls

With `forbid_unannotated_imports` on, an import is accepted if any of these is true:

- it is `unsafe` or `reflect` (these are governed by E012 instead) or the `own` package;
- it matches an `allow_unannotated_imports` glob;
- the registry has an entry for it (stdlib baseline, author schema, inline directive, or consumer schema);
- it belongs to the same Go module as the importing package.

Other imports produce E014, including standard-library packages the embedded baseline does not cover, such as `container/list`.

## Recommended setups

### Strict application with an audited escape hatch

The whole module is strict. One adapter package keeps its inline lifetime contracts and named exemptions, and the driver layer is disabled after review.

=== "TOML"

    ```toml
    version = "1"

    [[policies]]
    paths = ["github.com/acme/app/**"]
    mode = "strict"
    forbid_reflect = true
    doc = "Default for all application code."

    [[policies]]
    paths = ["github.com/acme/app/adapters/sqlx"]
    allow_inline_directives = ["lifetime"]
    expect_inline_directives = ["(*Rows).Close"]
    forbid_raw_pointers = false
    doc = "Rows.Scan requires &dest; Close contract reviewed in #1234."

    [[policies]]
    paths = ["github.com/acme/app/internal/driver/**"]
    mode = "disabled"
    doc = "Audited driver boundary; covered by integration tests."

    [[policies]]
    paths = ["github.com/acme/app/core/**"]
    inline_directives = "forbid"
    doc = "No inline contracts in core, ever."
    ```

=== "YAML"

    ```yaml
    version: "1"

    policies:
      - paths: ["github.com/acme/app/**"]
        mode: strict
        forbid_reflect: true
        doc: "Default for all application code."

      - paths: ["github.com/acme/app/adapters/sqlx"]
        allow_inline_directives: ["lifetime"]
        expect_inline_directives: ["(*Rows).Close"]
        forbid_raw_pointers: false
        doc: "Rows.Scan requires &dest; Close contract reviewed in #1234."

      - paths: ["github.com/acme/app/internal/driver/**"]
        mode: disabled
        doc: "Audited driver boundary; covered by integration tests."

      - paths: ["github.com/acme/app/core/**"]
        inline_directives: forbid
        doc: "No inline contracts in core, ever."
    ```

### Gradual rollout across a monorepo

Standard checking applies everywhere. One team's tree runs strict in report-only mode, and legacy code is excluded.

=== "TOML"

    ```toml
    version = "1"

    [[policies]]
    paths = ["**"]
    mode = "standard"
    strict_drops = true

    [[policies]]
    paths = ["github.com/acme/mono/payments/**"]
    mode = "strict"
    severity = "warning"

    [[policies]]
    paths = ["github.com/acme/mono/legacy/**"]
    mode = "disabled"
    ```

=== "YAML"

    ```yaml
    version: "1"

    policies:
      - paths: ["**"]
        mode: standard
        strict_drops: true

      - paths: ["github.com/acme/mono/payments/**"]
        mode: strict
        severity: warning

      - paths: ["github.com/acme/mono/legacy/**"]
        mode: disabled
    ```

!!! tip "Scope policies with nested `.borrow/` directories"
    A team can put `payments/.borrow/policy.borrow.toml` next to its code. Rules in a nested `.borrow/` directory apply only to packages under that directory, register after the root rules, and cannot affect sibling trees.

## See also

- [Diagnostics](diagnostics.md): every code policies enable.
- [CLI](cli.md): `-schema`, `-strict-drops`, `-no-auto-schema`, `-schema-coverage`.
- [Bazel](bazel.md): passing policy files to the Bazel rules.
- [Examples](examples.md): `examples/webapi/.borrow/policy.borrow.toml` is a working strict setup.
