# Integration manifests

This guide covers how to write, validate, and maintain an integration's `manifest.yaml`. For building
the integration itself, see [INTEGRATIONS.md](./INTEGRATIONS.md).

A manifest is a YAML file that describes what an integration instruments: its name, the Go modules it
traces, the kinds of operations it covers, and the systems it is bound to. Tooling reads it to inspect
integrations without parsing Go code. The tracer never loads it at runtime.

Every integration has one, named `manifest.yaml`, at the root of its directory. For example,
`contrib/redis/go-redis.v9/manifest.yaml`:

```yaml
_v: 1
name: github.com/redis/go-redis/v9
display_name: go-redis v9
description: Instruments Redis connection dialing, individual commands, and command pipelines through go-redis v9 clients,
  with context parenting and error reporting.
packages:
- name: github.com/redis/go-redis/v9
category:
- db.client
systems:
- redis
creation_date: '2023-04-28'
```

A new major version of a library normally gets its own contrib directory, and then its own manifest.
Helper modules (`otelc/`, `internal/`, test fixtures) don't have one.

## Schema

The public [Integration Manifest v1 JSON Schema][schema] is the source of truth for the format and for
the allowed `category` and `systems` values. All Datadog tracing libraries share it, and it gains new
values over time. Humans and coding agents must fetch the current version instead of relying on memory
or copying values from another manifest:

```shell
curl -fsSL https://raw.githubusercontent.com/DataDog/schema/main/integration-manifest/v1/manifest.schema.json
```

The [schema README][schema-readme] covers versioning.

## Fields

All eight fields are required, and unknown fields are rejected. Keep them in this order:

| Field | How to fill it in |
| --- | --- |
| `_v` | Always `1`. |
| `name` | The integration's `TracedPackage` in [instrumentation/packages.go](../instrumentation/packages.go), copied exactly. It must be unique across manifests. |
| `display_name` | The library's usual spelling, for example `gRPC`. At most 80 characters. |
| `description` | One sentence, normally starting with "Instruments", that covers what Datadog instruments. Mark optional behavior as optional. Leave out method lists and library features that are not instrumented. |
| `packages` | The Go modules the integration traces, sorted by name. Use module paths as they appear in the integration's `go.mod`, not package import paths. Use `[]` for the standard library, and for integrations that don't hook into a Go library, such as `contrib/haproxy/stream-processing-offload`, even if `go.mod` requires a related module. Versions don't belong here. |
| `category` | Every kind of customer-facing operation the integration instruments, sorted. Use `other` only on its own, when no other category applies. |
| `systems` | The specific systems, protocols, providers, services, or platforms the integration is bound to, sorted. Use `[]` when the backend is chosen at runtime, as in `database/sql`, or when none applies. |
| `creation_date` | The quoted `'YYYY-MM-DD'` author date of the commit that first added working instrumentation. |

`name` and `packages` can differ. `contrib/elastic/go-elasticsearch.v6` is named
`github.com/elastic/go-elasticsearch/v6` and lists the v6, v7, and v8 modules, because it traces all
three.

The list of allowed values is not enough to choose a `category` or a `systems` entry. Read the rules and
definitions in these schema annotations, which validators ignore:

- `properties.category`: `x-category-applicability` and `x-category-definitions`
- `properties.systems`: `x-system-applicability` and `x-system-definitions`

Choose values from what the integration's code does. A module name, a span tag, or an underlying
transport is not enough on its own.

Never invent a value. If the integration needs one that the schema lacks, follow
[Proposing a value][propose-value] in the schema repository.

## Add a manifest

1. [Register the integration](./INTEGRATIONS.md#7-register-the-integration) first, because `name` comes
   from its `TracedPackage`.
2. Fetch the [schema](#schema) and read its `category` and `systems` rules.
3. Read the integration's source, including its `orchestrion.yml`, its `otelc/` module, and any shared
   package it calls. Tests and docs can confirm what you find, but the source decides.
4. Find `creation_date`. For a new integration, use the date of your first commit with working
   instrumentation. It doesn't need to match the merge date. For an existing one, list the commits that
   added, copied, or renamed the file that holds its core instrumentation:

   ```shell
   git log --follow --diff-filter=ACR --name-status --date=short --format='%h %ad %s' -- contrib/<path>/<file>.go
   ```

   - Use the oldest commit where the file belongs to this integration, including under an earlier
     directory name.
   - On each `C` (copy) or `R` (rename) line, check what the source path instrumented. If it was another
     library, another major version, or the same library under a former module path, it is a different
     integration: stop there and ignore the older commits. For `contrib/labstack/echo.v4/echotrace.go`,
     the right date is 2020-07-22, when the file was copied from `contrib/labstack/echo`, not 2019-05-20,
     when the original was added.
   - Read the commit to confirm that it adds working instrumentation. If it only adds a stub, rerun the
     command without `--diff-filter=ACR` and use the first later commit that does.
   - If the integration has several instrumentation files, check each one and use the earliest date.
5. [Validate the manifest](#validate-a-manifest).

## Validate a manifest

Run these from the repository root for every manifest you add or change, before opening a pull request.

1. Validate against the public schema. This repository's CI does not do this for you. Any JSON Schema
   draft-07 validator that reads YAML works, for example [check-jsonschema][check-jsonschema]:

   ```shell
   check-jsonschema \
     --schemafile https://raw.githubusercontent.com/DataDog/schema/main/integration-manifest/v1/manifest.schema.json \
     contrib/<path>/manifest.yaml
   ```

   If you run the validator through a tool that downloads it, such as `uvx` or `pipx run`, pin an exact
   version.
2. Check that `name` matches `TracedPackage` and is unique:

   ```shell
   go test ./instrumentation -run TestManifestNameMatchesTracedPackage
   ```

3. Check that the integration's `go.mod` requires every module in `packages`, and that no contrib module
   is missing a manifest:

   ```shell
   go run ./scripts/gensupportedversions
   ```

   This writes `supported_versions.json`, which Git ignores. CI generates the same file from the
   manifests to list the library versions each integration supports.

These checks don't cover everything. Confirm by hand that the values match the source, that lists are
sorted, and that `creation_date` is not in the future.

## Keep a manifest up to date

Bug fixes, refactors, new tags, new options, and version bumps rarely need a manifest change. Update the
manifest in the same pull request when:

- The modules the integration traces change (`packages`).
- The integration starts or stops instrumenting a kind of operation (`category`).
- It gains or loses support for a specific system (`systems`).
- The `description` is no longer accurate.
- Its `TracedPackage` changes (`name`, and possibly `display_name`).

Change `creation_date` only to correct a mistake. When an integration is removed, delete its manifest
too.

[schema]: https://github.com/DataDog/schema/blob/main/integration-manifest/v1/manifest.schema.json
[schema-readme]: https://github.com/DataDog/schema/blob/main/integration-manifest/README.md
[propose-value]: https://github.com/DataDog/schema/blob/main/integration-manifest/README.md#proposing-a-value
[check-jsonschema]: https://github.com/python-jsonschema/check-jsonschema
