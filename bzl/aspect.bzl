"""Bazel aspect for hermetic, per-target borrow checking without `go list`."""

load("@rules_go//go:def.bzl", "GoArchive", "GoInfo", "go_context")
load("//bzl:providers.bzl", "BoolFlagInfo", "GoBorrowSchemasInfo")

_SCHEMA_EXACT_NAMES = (
    "borrow.toml",
    "borrow.yaml",
    "borrow.yml",
)

_SCHEMA_SUFFIXES = (
    ".borrow.toml",
    ".borrow.yaml",
    ".borrow.yml",
)

_GoBorrowAspectInfo = provider(
    doc = "Internal provider propagating borrow-check stamps and package-local schemas across deps/embed.",
    fields = {
        "stamps": "depset of File: stamp files from checked targets.",
        "package_schemas": "depset of struct(importpath = string, file = File): package-local data schemas.",
    },
)

def _is_schema_file(f):
    name = f.basename
    if name in _SCHEMA_EXACT_NAMES:
        return True
    for sfx in _SCHEMA_SUFFIXES:
        if name.endswith(sfx):
            return True
    return False

def _repo_module_id(label):
    if not label.repo_name:
        return "@"
    return "@" + label.repo_name

def _installsuffix(mode):
    s = mode.goos + "_" + mode.goarch
    if mode.race:
        s += "_race"
    elif mode.msan:
        s += "_msan"
    return s

def _go_borrow_aspect_impl(target, ctx):
    dep_stamps = []
    dep_pkg_schemas = []

    for attr_name in ("deps", "embed"):
        for dep in getattr(ctx.rule.attr, attr_name, []):
            if _GoBorrowAspectInfo in dep:
                info = dep[_GoBorrowAspectInfo]
                dep_stamps.append(info.stamps)
                dep_pkg_schemas.append(info.package_schemas)

    own_pkg_schemas = []
    if GoArchive in target:
        archive = target[GoArchive]
        target_ip = archive.data.importpath
        if target_ip and target_ip != "testmain":
            for data_dep in getattr(ctx.rule.attr, "data", []):
                if DefaultInfo in data_dep:
                    for f in data_dep[DefaultInfo].files.to_list():
                        if _is_schema_file(f):
                            own_pkg_schemas.append(struct(
                                importpath = target_ip,
                                file = f,
                            ))

    all_pkg_schemas = depset(direct = own_pkg_schemas, transitive = dep_pkg_schemas)

    # Only run borrow-checking actions on main-repo Go targets with real Go sources.
    if target.label.repo_name != "" or GoArchive not in target:
        stamps = depset(transitive = dep_stamps)
        return [
            _GoBorrowAspectInfo(
                stamps = stamps,
                package_schemas = all_pkg_schemas,
            ),
            OutputGroupInfo(go_borrow = stamps),
        ]

    archive = target[GoArchive]
    data = archive.data

    # Skip Bazel's auto-generated go_test testmain wrapper archive; its embedded
    # and dependent Go libraries are checked via attr_aspects propagation.
    if ctx.rule.kind == "go_test" and data.importpath == "testmain":
        stamps = depset(transitive = dep_stamps)
        return [
            _GoBorrowAspectInfo(
                stamps = stamps,
                package_schemas = all_pkg_schemas,
            ),
            OutputGroupInfo(go_borrow = stamps),
        ]

    go_srcs = [f for f in data.srcs if f.extension == "go"]
    if not go_srcs:
        stamps = depset(transitive = dep_stamps)
        return [
            _GoBorrowAspectInfo(
                stamps = stamps,
                package_schemas = all_pkg_schemas,
            ),
            OutputGroupInfo(go_borrow = stamps),
        ]

    go = go_context(ctx, maybe_needs_cc_toolchain = False)
    stdlib_export_dir = go.stdlib.root_file.dirname + "/pkg/" + _installsuffix(go.mode)

    input_files = list(go_srcs)
    input_depsets = [go.stdlib.libs]

    deps_json = []
    for dep_data in archive.transitive.to_list():
        if dep_data.label == data.label and dep_data.export_file == data.export_file:
            continue
        if not dep_data.export_file:
            continue
        dep_go_srcs = [f for f in dep_data.srcs if f.extension == "go"]
        input_files.append(dep_data.export_file)
        input_files.extend(dep_go_srcs)
        deps_json.append({
            "importpath": dep_data.importpath,
            "importmap": dep_data.importmap,
            "importpath_aliases": list(getattr(dep_data, "importpath_aliases", ())),
            "export_file": dep_data.export_file.path,
            "srcs": [f.path for f in dep_go_srcs],
            "module": _repo_module_id(dep_data.label),
        })

    # Package-local schemas from data attrs of this target and its transitive deps.
    pkg_schemas_by_ip = {}
    for ps in all_pkg_schemas.to_list():
        input_files.append(ps.file)
        paths = pkg_schemas_by_ip.get(ps.importpath, [])
        if ps.file.path not in paths:
            paths.append(ps.file.path)
            pkg_schemas_by_ip[ps.importpath] = paths

    pkg_schemas_json = [
        {
            "importpath": ip,
            "files": sorted(pkg_schemas_by_ip[ip]),
        }
        for ip in sorted(pkg_schemas_by_ip.keys())
    ]

    # Consumer schemas (policies allowed).
    consumer_schema_files = ctx.attr._consumer_schemas[DefaultInfo].files.to_list()
    input_files.extend(consumer_schema_files)

    # Schema hub (@go_borrow_schemas//:all by default): extra community schemas + Tier-3 author sets.
    extra_schema_files = []
    author_sets_json = []
    if GoBorrowSchemasInfo in ctx.attr._schema_hub:
        hub_info = ctx.attr._schema_hub[GoBorrowSchemasInfo]
        extra_schema_files = hub_info.extra_schemas.to_list()
        input_depsets.append(hub_info.extra_schemas)
        for aset in hub_info.author_schema_sets:
            input_depsets.append(aset.files)
            author_sets_json.append({
                "module": aset.module,
                "files": sorted([f.path for f in aset.files.to_list()]),
            })
    elif DefaultInfo in ctx.attr._schema_hub:
        extra_schema_files = ctx.attr._schema_hub[DefaultInfo].files.to_list()
        input_depsets.append(ctx.attr._schema_hub[DefaultInfo].files)

    strict_drops = ctx.attr._strict_drops[BoolFlagInfo].value

    manifest_file = ctx.actions.declare_file(target.label.name + ".go_borrow.manifest.json")
    stamp_file = ctx.actions.declare_file(target.label.name + ".go_borrow.ok")

    manifest_data = {
        "target": {
            "importpath": data.importpath,
            "srcs": [f.path for f in go_srcs],
            "module": _repo_module_id(target.label),
        },
        "stdlib_export_dir": stdlib_export_dir,
        "deps": deps_json,
        "package_schemas": pkg_schemas_json,
        "consumer_schemas": sorted([f.path for f in consumer_schema_files]),
        "extra_schemas": sorted([f.path for f in extra_schema_files]),
        "author_schema_sets": author_sets_json,
        "strict_drops": strict_drops,
        "stamp_file": stamp_file.path,
    }

    ctx.actions.write(
        output = manifest_file,
        content = json.encode(manifest_data),
    )

    ctx.actions.run(
        mnemonic = "GoBorrowCheck",
        progress_message = "Borrow-checking %{label}",
        executable = ctx.executable._checker,
        arguments = ["-manifest", manifest_file.path],
        inputs = depset(
            direct = [manifest_file] + input_files,
            transitive = input_depsets,
        ),
        outputs = [stamp_file],
    )

    stamps = depset(direct = [stamp_file], transitive = dep_stamps)
    return [
        _GoBorrowAspectInfo(
            stamps = stamps,
            package_schemas = all_pkg_schemas,
        ),
        OutputGroupInfo(go_borrow = stamps),
    ]

go_borrow_aspect = aspect(
    implementation = _go_borrow_aspect_impl,
    attr_aspects = ["deps", "embed"],
    attrs = {
        "_checker": attr.label(
            default = Label("//cmd/go-borrow"),
            executable = True,
            cfg = "exec",
        ),
        "_go_context_data": attr.label(
            default = Label("@rules_go//:go_context_data"),
        ),
        "_consumer_schemas": attr.label(
            default = Label("//bzl:consumer_schemas"),
        ),
        "_strict_drops": attr.label(
            default = Label("//bzl:strict_drops"),
        ),
        "_schema_hub": attr.label(
            default = Label("//bzl:schema_hub"),
        ),
    },
    toolchains = ["@rules_go//go:toolchain"],
    doc = """Hermetic borrow-checking aspect for rules_go targets.

Enable globally in .bazelrc with:
    build --aspects=@go_borrow//bzl:aspect.bzl%go_borrow_aspect --output_groups=+go_borrow

Configure via build flags:
    --@go_borrow//bzl:strict_drops=true
    --@go_borrow//bzl:consumer_schemas=//.borrow:schemas
    --@go_borrow//bzl:schema_hub=@go_borrow_schemas//:all
""",
)

def _go_borrow_aspect_test_impl(ctx):
    stamps = depset(transitive = [
        t[_GoBorrowAspectInfo].stamps
        for t in ctx.attr.targets
        if _GoBorrowAspectInfo in t
    ])
    script = ctx.actions.declare_file(ctx.label.name + "_test.sh")
    ctx.actions.write(
        output = script,
        content = "#!/usr/bin/env bash\nexit 0\n",
        is_executable = True,
    )
    return [
        DefaultInfo(
            executable = script,
            runfiles = ctx.runfiles(transitive_files = stamps),
        ),
    ]

go_borrow_aspect_test = rule(
    implementation = _go_borrow_aspect_test_impl,
    test = True,
    attrs = {
        "targets": attr.label_list(
            mandatory = True,
            aspects = [go_borrow_aspect],
            doc = "Go targets (go_library, go_binary, go_test) to borrow-check via go_borrow_aspect.",
        ),
    },
    doc = "Thin Bazel test wrapper that runs go_borrow_aspect over the specified Go targets.",
)
