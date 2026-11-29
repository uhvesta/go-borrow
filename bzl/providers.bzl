"""Shared providers, build settings, and schema hub rule for go-borrow Bazel integration."""

BoolFlagInfo = provider(
    doc = "Carries the boolean value of a go-borrow build setting flag.",
    fields = {
        "value": "bool: current value of the flag.",
    },
)

def _bool_flag_impl(ctx):
    return [BoolFlagInfo(value = ctx.build_setting_value)]

bool_flag = rule(
    implementation = _bool_flag_impl,
    build_setting = config.bool(flag = True),
    doc = "Self-contained boolean build setting (no bazel_skylib dependency).",
)

GoBorrowSchemasInfo = provider(
    doc = "Carries community/extra schemas and module-scoped author schema sets from @go_borrow_schemas.",
    fields = {
        "extra_schemas": "depset of File: community schema bundle files (consumer-tier, policies ignored).",
        "author_schema_sets": "list of struct(module = string, files = depset of File): Tier-3 author-shipped schemas scoped per Go module.",
    },
)

def _go_borrow_schema_hub_impl(ctx):
    extra_files = ctx.files.extra_schemas
    author_sets = []
    all_transitive = []

    for target, mod_path in ctx.attr.author_schemas.items():
        files = target[DefaultInfo].files
        author_sets.append(struct(
            module = mod_path,
            files = files,
        ))
        all_transitive.append(files)

    return [
        DefaultInfo(
            files = depset(direct = extra_files, transitive = all_transitive),
        ),
        GoBorrowSchemasInfo(
            extra_schemas = depset(direct = extra_files),
            author_schema_sets = author_sets,
        ),
    ]

go_borrow_schema_hub = rule(
    implementation = _go_borrow_schema_hub_impl,
    attrs = {
        "extra_schemas": attr.label_list(
            allow_files = True,
            default = [],
            doc = "Community schema files fetched via go_borrow_schemas.archive.",
        ),
        "author_schemas": attr.label_keyed_string_dict(
            allow_files = True,
            default = {},
            doc = "Map of filegroup/file target -> Go module import path for Tier-3 author-shipped schemas.",
        ),
    },
    doc = "Aggregates community schema archives and per-module author schemas for go_borrow_aspect.",
)
