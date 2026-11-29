"""Reusable Bazel rule and macro for running go-borrow hermetically in tests."""

def _sh_quote(s):
    return "'" + s.replace("'", "'\\''") + "'"

def _go_borrow_test_impl(ctx):
    checker_exe = ctx.executable._checker
    go_exe = ctx.executable._go_bin

    lines = [
        "#!/usr/bin/env bash",
        "set -euo pipefail",
        "",
        'RUNFILES_ROOT="$PWD"',
        'CHECKER="$RUNFILES_ROOT/"' + _sh_quote(checker_exe.short_path),
        'GO_BIN="$RUNFILES_ROOT/"' + _sh_quote(go_exe.short_path),
        "",
        'WS="${TEST_TMPDIR}/workspace"',
        'rm -rf "$WS"',
        'mkdir -p "$WS"',
        "",
        'export GOCACHE="${TEST_TMPDIR}/gocache"',
        'export GOPATH="${TEST_TMPDIR}/gopath"',
        'mkdir -p "$GOCACHE" "$GOPATH"',
        'export GO_BORROW_GO_BIN="$GO_BIN"',
        "",
        "# Materialize runfile symlinks as regular files so `go list` and",
        "# `go:embed` work cleanly inside Bazel's sandbox.",
    ]

    for f in ctx.files.srcs:
        rel = f.short_path
        if rel.startswith("../"):
            continue
        q_rel = _sh_quote(rel)
        lines.append('dst="$WS/"' + q_rel)
        lines.append('mkdir -p "$(dirname "$dst")"')
        lines.append('cp -L "$RUNFILES_ROOT/"' + q_rel + ' "$dst"')

    lines.append("")
    lines.append('args=("-dir" "$WS")')

    if ctx.attr.strict_drops:
        lines.append('args+=("-strict-drops")')

    for sf in ctx.files.schemas:
        lines.append('args+=("-schema" "$RUNFILES_ROOT/"' + _sh_quote(sf.short_path) + ")")

    for arg in ctx.attr.extra_args:
        lines.append("args+=(" + _sh_quote(arg) + ")")

    for pkg in ctx.attr.packages:
        lines.append("args+=(" + _sh_quote(pkg) + ")")

    lines.append("")
    lines.append('exec "$CHECKER" "${args[@]}"')
    lines.append("")

    script = ctx.actions.declare_file(ctx.label.name + "_runner.sh")
    ctx.actions.write(
        output = script,
        content = "\n".join(lines),
        is_executable = True,
    )

    runfiles = ctx.runfiles(
        files = ctx.files.srcs + ctx.files.schemas + [checker_exe, go_exe],
    )
    runfiles = runfiles.merge(ctx.attr._checker[DefaultInfo].default_runfiles)
    runfiles = runfiles.merge(ctx.attr._go_bin[DefaultInfo].default_runfiles)
    for target in ctx.attr.srcs + ctx.attr.schemas:
        runfiles = runfiles.merge(target[DefaultInfo].default_runfiles)

    return [
        DefaultInfo(
            executable = script,
            runfiles = runfiles,
        ),
    ]

_go_borrow_test = rule(
    implementation = _go_borrow_test_impl,
    test = True,
    attrs = {
        "packages": attr.string_list(
            default = ["./..."],
            doc = "Go package patterns to check relative to the materialized workspace root.",
        ),
        "srcs": attr.label_list(
            allow_files = True,
            doc = "Source files (including go.mod, *.go, and *.borrow.{toml,yaml,yml}) to materialize into the test workspace.",
        ),
        "schemas": attr.label_list(
            allow_files = True,
            doc = "Explicit .borrow.toml/.borrow.yaml/.borrow.yml schema files passed via -schema.",
        ),
        "strict_drops": attr.bool(
            default = False,
            doc = "When True, passes -strict-drops to report E008 errors on unclosed must_drop resources.",
        ),
        "extra_args": attr.string_list(
            default = [],
            doc = "Additional CLI flags passed to go-borrow before the package patterns.",
        ),
        "_checker": attr.label(
            default = Label("//cmd/go-borrow"),
            executable = True,
            cfg = "target",
        ),
        "_go_bin": attr.label(
            default = Label("@rules_go//go"),
            executable = True,
            cfg = "target",
        ),
    },
)

def go_borrow_test(
        name,
        packages = ["./..."],
        srcs = [],
        schemas = [],
        strict_drops = False,
        extra_args = [],
        **kwargs):
    """Runs go-borrow hermetically as a Bazel test target.

    Args:
        name: Name of the test target.
        packages: List of Go package patterns to borrow-check (default: ["./..."]).
        srcs: Labels of workspace source files (go.mod, .go files, schemas) to
            materialize into the sandboxed test workspace.
        schemas: Explicit schema files passed to go-borrow via -schema flags.
        strict_drops: Whether to enable -strict-drops (E008 checks).
        extra_args: Additional CLI flags forwarded to go-borrow.
        **kwargs: Standard Bazel test attributes (tags, timeout, size, etc.).
    """
    _go_borrow_test(
        name = name,
        packages = packages,
        srcs = srcs,
        schemas = schemas,
        strict_drops = strict_drops,
        extra_args = extra_args,
        **kwargs
    )
