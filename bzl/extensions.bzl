"""Bzlmod module extension for wiring community and author-shipped go-borrow schemas."""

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

def _is_schema_filename(name):
    if name in _SCHEMA_EXACT_NAMES:
        return True
    for sfx in _SCHEMA_SUFFIXES:
        if name.endswith(sfx):
            return True
    return False

def _sanitize_dirname(s):
    out = []
    for ch in s.elems():
        if ch.isalnum() or ch in ("-", "_", "."):
            out.append(ch)
        else:
            out.append("_")
    res = "".join(out).strip(".")
    return res if res else "mod"

def _walk_schema_files(root_path, skip_hidden_dirs = True):
    """Iteratively walks root_path and returns sorted (rel_path, path) pairs for schema files."""
    found = []
    stack = [(root_path, "")]

    # Starlark has no recursion or while-loops; bounded iteration handles arbitrarily large repos.
    for _ in range(1000000):
        if not stack:
            break
        cur_path, rel_prefix = stack.pop()
        entries = cur_path.readdir()
        for entry in entries:
            name = entry.basename
            rel = name if not rel_prefix else (rel_prefix + "/" + name)
            if entry.is_dir:
                if skip_hidden_dirs and name.startswith("."):
                    continue
                stack.append((entry, rel))
            elif _is_schema_filename(name):
                found.append((rel, entry))

    return sorted(found, key = lambda pair: pair[0])

def _schema_hub_repo_impl(rctx):
    archives = json.decode(rctx.attr.archives_json)
    extra_files = []

    for arch in archives:
        dest = "extra/" + _sanitize_dirname(arch["name"])
        kwargs = {
            "url": arch["urls"],
            "output": dest,
        }
        if arch.get("sha256"):
            kwargs["sha256"] = arch["sha256"]
        if arch.get("integrity"):
            kwargs["integrity"] = arch["integrity"]
        if arch.get("strip_prefix"):
            kwargs["stripPrefix"] = arch["strip_prefix"]
        rctx.download_and_extract(**kwargs)

        root = rctx.path(dest)
        for rel, _entry in _walk_schema_files(root, skip_hidden_dirs = True):
            extra_files.append(dest + "/" + rel)

    author_groups = {}
    for idx in range(len(rctx.attr.go_module_anchors)):
        anchor = rctx.attr.go_module_anchors[idx]
        mod_path = rctx.attr.go_module_importpaths[idx]
        mod_root = rctx.path(anchor).dirname
        safe_dir = "authors/" + _sanitize_dirname(mod_path)

        files = author_groups.get(mod_path, [])
        for rel, entry in _walk_schema_files(mod_root, skip_hidden_dirs = True):
            dest_rel = safe_dir + "/" + rel
            rctx.symlink(entry, dest_rel)
            files.append(dest_rel)
        if files:
            author_groups[mod_path] = sorted(files)

    providers_bzl = str(rctx.attr._providers_bzl)
    lines = [
        'load("{}", "go_borrow_schema_hub")'.format(providers_bzl),
        "",
    ]

    author_map_entries = []
    sorted_mods = sorted(author_groups.keys())
    for i, mod_path in enumerate(sorted_mods):
        fg_name = "author_{}".format(i)
        lines.append("filegroup(")
        lines.append('    name = "{}",'.format(fg_name))
        lines.append("    srcs = [")
        for rel in author_groups[mod_path]:
            lines.append('        "{}",'.format(rel))
        lines.append("    ],")
        lines.append(")")
        lines.append("")
        author_map_entries.append((":" + fg_name, mod_path))

    lines.append("go_borrow_schema_hub(")
    lines.append('    name = "all",')
    lines.append("    extra_schemas = [")
    for rel in sorted(extra_files):
        lines.append('        "{}",'.format(rel))
    lines.append("    ],")
    lines.append("    author_schemas = {")
    for fg_label, mod_path in author_map_entries:
        lines.append('        "{}": "{}",'.format(fg_label, mod_path))
    lines.append("    },")
    lines.append('    visibility = ["//visibility:public"],')
    lines.append(")")
    lines.append("")

    rctx.file("BUILD.bazel", "\n".join(lines), executable = False)

_schema_hub_repo = repository_rule(
    implementation = _schema_hub_repo_impl,
    attrs = {
        "archives_json": attr.string(default = "[]"),
        "go_module_anchors": attr.label_list(default = []),
        "go_module_importpaths": attr.string_list(default = []),
        "_providers_bzl": attr.label(
            default = Label("//bzl:providers.bzl"),
        ),
    },
    doc = "Hub repository aggregating community schema archives and symlinked Go module author schemas.",
)

_archive_tag = tag_class(
    doc = "Fetches a community schema archive bundle, exposed as extra consumer schemas (policies ignored).",
    attrs = {
        "name": attr.string(
            mandatory = True,
            doc = "Unique name for this community schema bundle.",
        ),
        "urls": attr.string_list(
            mandatory = True,
            doc = "Mirror URLs for the schema archive (tar.gz, zip, etc.).",
        ),
        "sha256": attr.string(
            default = "",
            doc = "Expected SHA-256 checksum of the archive.",
        ),
        "integrity": attr.string(
            default = "",
            doc = "Expected Subresource Integrity (SRI) checksum of the archive.",
        ),
        "strip_prefix": attr.string(
            default = "",
            doc = "Directory prefix to strip when extracting the archive.",
        ),
    },
)

_go_module_tag = tag_class(
    doc = "Symlinks author-shipped *.borrow.{toml,yaml,yml} files from an existing go_deps repository as Tier-3 schemas scoped to importpath.",
    attrs = {
        "anchor": attr.label(
            mandatory = True,
            doc = "Label of a file at the root of the go_deps repository (e.g. '@com_github_foo_bar//:BUILD.bazel').",
        ),
        "importpath": attr.string(
            mandatory = True,
            doc = "Real Go module path that scopes the discovered author schemas (e.g. 'github.com/foo/bar').",
        ),
    },
)

def _go_borrow_schemas_impl(module_ctx):
    archives_by_name = {}
    go_modules_by_path = {}
    all_pinned = True

    for mod in module_ctx.modules:
        for a in mod.tags.archive:
            if a.name not in archives_by_name:
                if not a.sha256 and not a.integrity:
                    all_pinned = False
                archives_by_name[a.name] = {
                    "name": a.name,
                    "urls": list(a.urls),
                    "sha256": a.sha256,
                    "integrity": a.integrity,
                    "strip_prefix": a.strip_prefix,
                }
        for gm in mod.tags.go_module:
            if gm.importpath not in go_modules_by_path:
                go_modules_by_path[gm.importpath] = gm.anchor

    archives_list = [archives_by_name[k] for k in sorted(archives_by_name.keys())]
    sorted_mod_paths = sorted(go_modules_by_path.keys())
    anchors = [go_modules_by_path[p] for p in sorted_mod_paths]

    _schema_hub_repo(
        name = "go_borrow_schemas",
        archives_json = json.encode(archives_list),
        go_module_anchors = anchors,
        go_module_importpaths = sorted_mod_paths,
    )

    return module_ctx.extension_metadata(reproducible = all_pinned)

go_borrow_schemas = module_extension(
    implementation = _go_borrow_schemas_impl,
    tag_classes = {
        "archive": _archive_tag,
        "go_module": _go_module_tag,
    },
    doc = "Creates the @go_borrow_schemas hub repository containing community schema archives and symlinked author-shipped schemas from go_deps modules.",
)
