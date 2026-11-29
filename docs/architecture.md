# Architecture

go-borrow is a static analyzer built on `go/types`. It loads packages, builds a registry of ownership contracts for every symbol they touch, lowers each function into a small control-flow IR, and runs dataflow passes over that IR. Programs do not change at runtime. The `own` package is a set of thin generic wrappers, and the checker reads them only as type information.

## Pipeline

```mermaid
flowchart TD
    CLI["cmd/go-borrow<br/>flags, output, exit codes"] --> AN["analyzer<br/>CheckPackages / CheckSchemas / AnalyzeSchemaCoverage"]
    AN --> LD["loader<br/>go list -deps -json -export<br/>+ go/types"]
    LD --> REG["Schema registry assembly<br/>(5 tiers, per-package for nested .borrow/)"]
    STD[("stdlib.borrow.toml<br/>(embedded)")] --> REG
    DIR["inline //borrow: directives"] --> REG
    FILES[".borrow.toml / .borrow.yaml<br/>author + consumer + -schema"] --> REG
    REG --> POL["ResolvePolicy<br/>effective policy per package"]
    POL -->|disabled| SKIP["skip package"]
    POL --> PC["analyzer.CheckPolicy<br/>E012 · E013 · E014 · E015 · E016"]
    POL --> IR["ir.BuildPackageResolved<br/>CFG IR per function + closures"]
    IR --> LV["liveness<br/>backward dataflow"]
    IR --> MV["moveck<br/>forward dataflow<br/>E001 · E002 · E008 · E009*"]
    LV --> LN["loanck (NLL)<br/>forward dataflow<br/>E003–E007 · E009 · E010 · E011"]
    IR --> LN
    PC --> DG["Diagnostics<br/>dedupe · sort · severity downgrade"]
    MV --> DG
    LN --> DG
    DG --> OUT["text / -json<br/>exit 0 · 1 · 2"]
```

\* moveck reports the E009 case where a goroutine captures a value that has a deferred drop pending. All other E009 cases are reported by loanck.

## Packages

| Package | Responsibility |
| --- | --- |
| `own` | The runtime API: `Own`, `Ref`, `Mut`, `Shared`, `With`, `WithMut`, `BorrowField`, and the rest. It has no analysis logic. See [Ownership API](ownership-api.md). |
| `loader` | Resolves patterns with one `go list -deps -json -export` call, and falls back to a listing without export data if that fails. Type-checks workspace packages from source. Imports the standard library and external dependencies from gc export data, with a process-wide cache for stdlib export data. Returns `LoadedPackage` values with module identity and dependency metadata. |
| `schema` | The ownership registry: the TOML and YAML parsers, `include` resolution, the embedded standard-library baseline, producer-contract locking, and policy decoding, resolution and glob matching. |
| `ir` | Lowers `go/ast` and `go/types` into the CFG IR. Classifies every local by ownership kind, extracts `//borrow:` directives, and applies schema contracts at call sites. `FormatFunction` renders the IR for `-dump-ir`. |
| `borrowck` | The dataflow passes (`liveness`, `moveck`, `loanck`) and the `Diagnostic` type, including its text format. |
| `analyzer` | Orchestration: builds per-package registries, resolves policies, runs the policy checks (E012–E016), schema validation (`-check-schema`), and the coverage report (`-schema-coverage`). |
| `cmd/go-borrow` | The CLI. See [CLI](cli.md). |

## Schema registry assembly

`analyzer.BuildRegistry` combines contracts in five tiers. A later tier may refine an earlier one, but it cannot override a contract the producing module locked.

| Tier | Source | Scope | Policies |
| --- | --- | --- | --- |
| 1 | `stdlib.borrow.toml`, embedded in the `schema` package | standard library | — |
| 2 | inline `//borrow:` directives, dependencies first, then targets | the declaring package | — |
| 3 | author schemas shipped next to the code: (a) in dependency package directories, (b) in target package directories | only the module that ships them | **ignored** |
| — | `LockExisting()` marks every Tier 1–3 entry as producer-locked | | |
| 4 | consumer workspace: module-root `borrow.*` / `*.borrow.*` files, `<root>/.borrow/` (recursive), then nested `.borrow/` directories | workspace. A nested `.borrow/` directory applies only to packages in its subtree. | applied |
| 5 | `-schema` paths in order (a directory is loaded recursively) | anything | applied |

How the tiers behave:

- Tiers 4 and 5 load with `ForbidOverrideLocked`. An entry that would redefine a locked producer symbol is skipped. Consumers can annotate symbols the producer left open, but cannot weaken a producer's contract.
- `-no-auto-schema` turns off Tier 4 only.
- The workspace root is the main module directory that contains `-dir`, or else the nearest `go.mod` above it.
- When targets sit under different nested `.borrow/` directories, `buildPackageRegistries` clones the base registry for each subtree. Each package is checked against exactly the contracts and policies that apply to its location.

See [Schemas](schemas.md) and [Inline directives](inline-directives.md) for authoring.

## The IR

Each function, and each closure as a separate `Function` named `Outer$closureN`, is lowered to a control-flow graph of basic blocks.

```text
Function { Name, Locals, Blocks, Loans, Entry, DeclaredReturnOrigins }
BasicBlock { ID, Label, Stmts, Term, Preds }
Point { Block, StmtIdx }
```

### Locals and kinds

Every variable, parameter and compiler temporary (`$tN`) becomes a `Local`. Its **kind** comes from its type:

| Kind | Source |
| --- | --- |
| `owned` | `own.Own[T]`, or a type whose schema mode is `owned` (for example `*os.File`) |
| `ref` | `own.Ref[T]`, or schema mode `ref` |
| `mut` | `own.Mut[T]`, or schema mode `mut` |
| `shared` | `own.Shared[T]`, or schema mode `shared` |
| `copy` | everything else |

Container types such as slices, maps and arrays take the strongest kind among their elements, in the order `mut` > `ref` > `owned`. A pointer to a named type is classified by its element type. Locals also carry `MustDrop`, `MustDropFields`, `DropMethods`, `IsParam` and `ConsumedParam`, which the drop and move analyses use.

### Places

A `Place` is a local plus a projection path: `.Field`, `*` (deref), or `[i]` (index). Two places conflict unless they are provably disjoint:

- places with different base locals never conflict;
- `a.X` and `a.Y` do not conflict;
- a prefix conflicts with its extensions: `a` conflicts with `a.X`;
- index projections and mixed projection kinds are treated as conflicting.

### Statements and terminators

| Statement | Meaning |
| --- | --- |
| `init x` / `x = y` | Initialize, or copy or move into a place (`IsMove` marks a move). |
| `x = &shared p (loan L)` / `&mut` | Create a borrow and record a `Loan{Kind, Borrowed, Target, Point}`. |
| `reborrow` | Derive a borrow from an existing borrow. Origins propagate. `Merge` joins origins instead of replacing them. |
| `read p` / `write p` | A use or mutation of a place. |
| `drop p` / `defer_drop p` | Release a resource. The flags are `Explicit`, `Deferred` and `ByRefCapture`, plus a reason such as `Close()` or `unacquired on error path`. |
| `move p` | Consume a value. `Reason` names the consumer, such as `Consume()`. |
| `spawn [..]` | Values crossing a concurrency boundary: a `go` statement, a channel send (`ViaChannel`), a parameter declared `escapes = true` (`EscapeCallee`), or a store into a package global. |
| `return (..)` | The returned values. These are checked against `DeclaredReturnOrigins` (`borrows_from`). |
| `storage_dead x` | The local's lifetime ends, and loans on it are killed. |
| `shallow_copy p` | A non-copyable inner value is copied out (E010). |
| `raw_ptr_escape p` | A raw pointer leaves its scope (E011). |

The terminators are `goto`, `branch`, `switch`, `return` and `unreachable`.

Schema contracts apply while lowering call sites:

- a `move` parameter becomes `move`;
- a `ref` / `mut` parameter becomes a borrow that lasts for the call;
- an `owned` return becomes `init`;
- a `ref` / `mut` return is tied to its `borrows_from` origin. A return without an origin is tied to every borrowed argument.

Closures are summarized by their effects. The summary applies wherever the closure is called, deferred or spawned.

Run `go-borrow -dump-ir` to see the IR:

```text
fn Conflict {
  local _0 (cfg): github.com/uhvesta/go-borrow/own.Own[example.com/app/e003.Config] [owned]
  local _1 (r): github.com/uhvesta/go-borrow/own.Ref[example.com/app/e003.Config] [ref]
  local _2 (m): github.com/uhvesta/go-borrow/own.Mut[example.com/app/e003.Config] [mut]

  bb0 (entry):
    [0] init cfg
    [1] r = &shared cfg (loan L0)
    [2] m = &mut cfg (loan L1)
    [3] write m
    [4] read r
    -> return
}
```

## Dataflow passes

`borrowck.CheckFunction` first computes block predecessors, then runs three passes. Each pass iterates to a fixed point before it reports anything, so loops and joins are handled soundly.

### 1. Liveness (backward)

This is a standard backward may-analysis. For every `Point` it computes `LiveIn` and `LiveOut`, the sets of locals whose current value may still be read later. Uses come from reads, writes through projections, borrows of a base, drops, moves, spawn captures, and returns. Kills come from whole-local assignment, initialization, a fresh borrow target, and `storage_dead`. Liveness also records the position of each local's next use. loanck uses it for its `borrow later used here` notes.

### 2. moveck (forward)

This pass tracks the initialization state of every place: `uninit`, `init`, `moved` or `maybeMoved`. Parameters start as `init`. At a join point, a place that is `moved` on some incoming paths becomes `maybeMoved`. The pass also tracks scheduled deferred drops and the aliases created by by-reference captures.

It reports:

- **E001** and **E002**: uses or second moves of moved places, and conflicts with deferred drops;
- **E008**, when strict drops are on: at each `return` terminator, any `must_drop` local or field that is still `init`, plus overwrites of open resources;
- **E009**: a goroutine that captures a value whose deferred drop is pending.

A resource that was "unacquired on error path" (the `err != nil` branch after a constructor) is treated as moved, so it is not reported as leaked.

### 3. loanck (forward, NLL)

This pass tracks borrow **origins**: for every local holding a reference, the set of loans it may point into. A loan is *issued* at its borrow statement and *killed* when its borrowed base is reassigned, re-initialized, or goes `storage_dead`.

The pass is non-lexical, unlike scope-based borrow checking. **A loan is active at a point only if some local whose origin contains it is live there.** Once the last use of `r` has passed, its loan stops constraining the owner, even though `r` is still in scope.

At every statement, loanck compares the place being accessed with the active loans, using `PlacesConflict`. It reports:

- **E003**: a new borrow that is incompatible with an active loan;
- **E004**: a write or assignment under an active loan, or a write through a `ref` or `shared` handle;
- **E005**: a read of the owner under an active `mut` loan;
- **E006**: a move or drop under an active loan;
- **E007**: a returned origin rooted in a local, a consumed parameter, or the wrong `borrows_from` parameter, and an origin stored into a global;
- **E009**: a borrow captured by a goroutine, sent over a channel, or passed to an escaping parameter, and an owned value that is still used after a spawn;
- **E010** and **E011**: shallow-copy and raw-pointer escape statements.

### How the passes interact

moveck and loanck are independent. Both read the IR, neither reads the other's results, and their order does not matter. loanck depends on liveness. The diagnostics from both are merged, deduplicated by `(code, position)`, and sorted by position, code and message.

`analyzer.CheckPackage` then adds the policy diagnostics from `CheckPolicy`. If the effective severity is `warning`, it downgrades every diagnostic except E015 under `forbid`.

## Limitations and soundness notes

go-borrow is a lint for code written in the `own` style. It is not a proof of memory safety for arbitrary Go.

- **Intraprocedural.** Each function is checked on its own. Calls are modeled only through their signatures and schema contracts. A callee with no contract is inferred from its Go types, and `-schema-coverage` lists these inferred symbols.
- **Conservative projections.** Index projections, and mixed field/deref/index paths, are assumed to overlap. So `a[i]` and `a[j]` conflict even when the indices differ.
- **Contracts are trusted.** A schema that declares a function `copy` when it actually retains its argument hides real aliasing. E016 catches drift between a contract and its signature, not lies in the contract's semantics. Lock producer contracts and review consumer schemas.
- **Ordinary Go is mostly unchecked.** A plain `*T`, map, or slice that never touches an `own` type or an annotated type is classified `copy` and is not tracked. Use `forbid_raw_pointers` and `forbid_unannotated_imports` (see [Policies](policies.md)) to move a package fully onto checked types.
- **`unsafe` and `reflect`** can circumvent any static model. Forbid them with policy (E012) wherever the guarantees matter.
- **Concurrency.** E009 covers `go` statements, channel sends and `escapes = true` parameters. Other synchronization, such as sharing through a mutex-protected global, is outside the model. Use `own.Shared` for data meant to be shared.
- **Disabled packages are opaque.** `mode = "disabled"` skips the package entirely, including schema validation.

## Programmatic use

The `analyzer` package exposes the same pipeline the CLI uses.

```go
package main

import (
	"fmt"
	"os"

	"github.com/uhvesta/go-borrow/analyzer"
)

func main() {
	results, err := analyzer.CheckPackages(".", []string{"./..."}, analyzer.Config{
		StrictDrops: true,
		SchemaPaths: []string{"ci/policy.borrow.toml"},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	failed := false
	for _, res := range results {
		for _, d := range res.Diagnostics {
			fmt.Fprintln(os.Stderr, d.Format(res.Fset))
			if d.Severity != "warning" {
				failed = true
			}
		}
	}
	if failed {
		os.Exit(1)
	}
}
```

| API | Purpose |
| --- | --- |
| `CheckPackages(workDir, patterns, cfg) ([]PackageResult, error)` | Load, build the registries, and check every matched package. |
| `CheckSchemas(workDir, patterns, cfg) ([]PackageResult, error)` | Validate the registry against the installed packages (`-check-schema`). |
| `AnalyzeSchemaCoverage(workDir, patterns, cfg) (*CoverageReport, error)` | Count the external symbols that have contracts and those that are inferred. `CoverageReport.Format()` renders the `-schema-coverage` text. |
| `BuildRegistry(workDir, pkgs, cfg) (*schema.Registry, error)` | Build the five-tier registry for already-loaded packages. |
| `CheckPackage(pkg, reg, borrowck.Options) PackageResult` | Check a single package against a registry. Applies its policy and severity. |
| `CheckPolicy(pkg, reg, policy) []borrowck.Diagnostic` | Run only the policy checks (E012–E016). |
| `ValidatePackageSchema(*types.Package, reg) []SchemaIssue` | Validate the registry entries for a single `types.Package`. |
| `PackageSchemaCoverage(pkgs, reg) *CoverageReport` | Coverage for already-loaded packages. |

`Config` has the fields `StrictDrops`, `SchemaPaths`, `NoAutoSchema` and `DumpIR`. Each `PackageResult` carries the `ImportPath`, the `Fset`, the lowered `Functions` (useful with `ir.FormatFunction`), and the `Diagnostics`.

For finer control, compose the layers yourself:

```go
pkgs, err := loader.LoadPackages(".", []string{"./..."})
if err != nil {
	log.Fatal(err)
}
cfg := analyzer.Config{StrictDrops: true}
reg, err := analyzer.BuildRegistry(".", pkgs, cfg)
if err != nil {
	log.Fatal(err)
}
for _, pkg := range pkgs {
	pol := reg.ResolvePolicy(pkg.ImportPath, cfg.StrictDrops)
	fmt.Printf("%s: mode=%s severity=%s\n", pkg.ImportPath, pol.Mode, pol.Severity)

	res := analyzer.CheckPackage(pkg, reg, borrowck.Options{StrictDrops: cfg.StrictDrops})
	for _, fn := range res.Functions {
		fmt.Print(ir.FormatFunction(fn))
	}
	for _, d := range res.Diagnostics {
		fmt.Println(d.Format(res.Fset))
	}
}
```

!!! note
    `BuildRegistry` returns the base registry. `CheckPackages` also clones it for each nested `.borrow/` subtree. If you call `CheckPackage` directly with the base registry, nested-directory policies are not applied.

Lower-level entry points are `ir.BuildPackage` (which merges inline directives into a cloned registry), `ir.BuildFunc`, and `borrowck.CheckFunction(fn, borrowck.Options{StrictDrops: ...})` for a single IR function.

## See also

- [Getting started](getting-started.md)
- [Diagnostics](diagnostics.md)
- [Policies](policies.md)
- [Bazel](bazel.md)
- [Examples](examples.md)
