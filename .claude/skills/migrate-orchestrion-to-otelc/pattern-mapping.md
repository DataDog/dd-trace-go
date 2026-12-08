# Orchestrion aspect patterns → otelc

Reproduce each aspect's behaviour and nothing more. Exact syntax and semantics come from the sources
in `references.md`.

## Advice → otelc rule

| Orchestrion advice | otelc equivalent |
|---|---|
| `wrap-expression` on a `function-call` | `wrap_call` with a `replace` template, or an `inject_hooks` after-hook when acting on the constructor's result is easier. The template reads the enclosing function with `.FuncArgumentOfType` / `.FuncReturnOfType` / `.FuncArgumentThatImplements`, so an in-scope `context.Context` can be passed into the call, and the call itself with `.CallReceiver`, `.CallArguments` and `.CallArgument N`, so it can rebuild a method call around a wrapped receiver (`{{ .CallReceiver }}.With(fields...).Info({{ .CallArguments }})`) |
| `append-args` | `wrap_call` with a `replace` template: a function literal with the callee's signature that passes it a copy of the options with the new ones added, called with `{{ .CallArguments }}`. Each rule imports the library under its own alias (`contrib/connectrpc.com/connect.v2/otelc/otelc.yaml`, and the `wrap_call` section of `contrib/OTELC.md`). Not `append_args` with `variadic_type`: it writes into the spare capacity of a spread slice, which mutates the caller's slice and races with concurrent calls, and it breaks a call that passes one multi-value call (https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/1949) |
| `replace-function` | paired before/after hooks: the before-hook calls the drop-in, keeps its result with `SetData` and calls `SetSkipCall(true)`; the after-hook writes it with `SetReturnVal`. Guard re-entrancy if the drop-in calls the target again |
| `prepend-statements` in a `function-body` | `inject_hooks`, or `inject_code` when the code must run in-package |
| `order:` on `prepend-statements` | `order` on the `inject_code` modifier. A rule with a higher `order` is applied later, so its code runs first at the start of the function, as in Orchestrion. For other advice, see `feature-gaps.md` |
| `add-struct-field` | `add_struct_fields`, when the field is read in-package. A hook cannot read the new field, so for a hook keep the state in a side table instead (see below) |
| `wrap-expression` on a `struct-literal` | `where: {struct_literal:}` with `set_fields`: `value:` to set a field, `wrap:` to wrap what the literal already assigns. `wrap_literal` wraps the whole literal, for instrumentation that needs several of its fields |
| `assign-value` | `assign_value`: `replace:` for a new expression, `wrap:` to keep the original as `{{ . }}` |
| `inject-declarations` | `add_file`: a Go file with `//go:build ignore` in the rules module, copied into the target package at build time. It can declare types, functions, methods on the target's types, and a `//go:linkname` to an unexported contrib function. Nothing is needed when the declaration only linked a hook, since otelc links hooks itself. For `package main`, see `feature-gaps.md` |
| `add-blank-import` | the rule's top-level `imports:` map |

## Join point → otelc selector

| Orchestrion join point | otelc |
|---|---|
| `function-body` over `function` (`name`, `receiver`) | `where: {func:, recv:}` |
| `function` with `signature` / `signature-contains` | `where:` filters `signature`, `signature_contains`, `result`, `last_result`, `param`. `inject_hooks` and `inject_code` read them; other rule kinds drop them silently |
| `function` with `result-implements` / `final-result-implements` / `argument-implements` | `where:` filters `result_implements`, `last_result_implements`, `param_implements`, read by `inject_hooks` only. In templates, `.FuncArgumentThatImplements` / `.FuncReturnThatImplements` |
| `function-call` | `where: {function_call: "import/path.Func"}` |
| `function-call` on a method | `where: {method_call: "import/path.*Type.Method"}`, without `*` for a value receiver. Never matches a call through an interface-typed receiver |
| `struct-definition` | `where: {struct:}` |
| `struct-literal` | `where: {struct_literal: "import/path.TypeName"}`, matching literals written in the `target:` package |
| `declaration-of`, `value-declaration` | `where: {identifier:, kind: var\|const}` |
| `directive` (`dd:span`) | `where: {directive:}` with `expand_directive`, on functions and function literals. The template reads the directive's arguments with `.DirectiveArgs` / `.DirectiveArg <key>` |
| `import-path`, `package-name`, `package-filter` | `target:`, exact or glob; `$root` for the module being built |
| `test-main` | nothing; see `feature-gaps.md` |
| `all-of` | flat keys in one `where` are an implicit conjunction |
| `one-of` | one rule per alternative |
| `not` | a `target:` list with `not:` entries when it excludes packages; otherwise see `feature-gaps.md` |

`//orchestrion:ignore` in source maps to `//otelc:ignore`, on a function, a file, or the
statement holding a call. otelc does not read the orchestrion directive, so a fixture that uses it
needs both. The `docs/configuration.md` section on source directives lists the limits.

`tracer-internal: true` needs no equivalent. otelc weaves dd-trace-go's own packages like any
other, so name them in `target:`.

`version: <start>,<end>` binds a rule to a range of the target library. Orchestrion has no
equivalent, so use it only when the hook depends on that range.

## Porting a template to `inject_code`

`inject_code` takes a raw string (`raw:`) rendered as a `text/template`, so the snippet reads the
matched function instead of naming its identifiers:
- `.FuncArgument N` for a parameter, `.Receiver` for a method's receiver, `.FuncReturn N` for a
  result, and `.FuncArgumentOfType` / `.FuncReturnOfType` (or `.FuncArgumentThatImplements` /
  `.FuncReturnThatImplements` for an interface) to pick one by type rather than position.
- Parameters and results the target leaves unnamed, or names `_`, get a synthetic name the first
  time the template reads them.
- Imports the snippet needs come from the rule's top-level `imports:`.
- It lands at the top of the body, unless `pattern:` plus `placement: before|after` anchor it to a
  statement.

Resolve every identifier through a template variable, as `ddtrace/tracer/otelc.yaml` does. A
literal name breaks when the target renames it, and the compile error then points inside an
instrumented copy of the package, nowhere near the yaml.

The snippet compiles inside the target package, so the target module's `go` directive caps its
language version. When the snippet needs a newer one, for example to use `any` or call a generic
function, set `lang:` on the `inject_code` modifier. `add_file` has no such key, and it blanks every
`//go:build` line in the copied file, so `//go:build go1.N` cannot raise it either. Against an old
dependency, keep `add_file` code to old syntax, and when the contrib's entry point is generic, add a
non-generic one for it to call.

## Reaching state the aspect read in-package

Hooks compile against the unmodified library. They can read and write its exported fields, but not
its unexported ones, and not fields added by `add_struct_fields`. For either, wrap a public
accessor's return value, or read the field in-package with `inject_code`
(`transport_round_trip_tracer_internal` in `contrib/net/http/otelc/otelc.yaml`).

Prefer a hook with the per-object state in a side table. This replaces an added field such as an
"already wrapped" flag or a per-router config, and lets the hook call the contrib directly. When
the state is the same for every object, one package variable is enough. That is not the case when
the contrib reads global settings as it builds the state, such as a router's config: one variable
would keep the settings from the first object for every object. Otherwise use a `sync.Map` keyed by
`weak.Make(obj)`:

- A value must not reach its key, or the object is never freed. Store the contrib's wrapper with
  its object field nil, and set the field on a copy for each call.
- A weak key does not remove its entry. Delete it with `runtime.AddCleanup` on the object, and do
  not capture the object in the cleanup.
- `LoadOrStore` keeps one value per object when goroutines race. Register the cleanup only when
  the store happened.

`contribRouter` in `contrib/gorilla/mux/otelc/hooks.go` does all three.

Run the code in-package only when the hook cannot do the job, for example when it must read an
unexported field. Then move the whole template into the target package:

- `add_struct_fields` adds the field.
- `add_file` adds the template as a function or as a method on the target type, together with any
  types and helpers it needs and a `//go:linkname` to the contrib when it calls an unexported
  contrib function.
- `inject_code` at the top of the target function calls it, for example
  `if {{ .Receiver }}.__dd_serveHTTP(w, req) { return }`.

This code compiles as part of the library, so it reads the added field directly. The runtime GLS
rules in `ddtrace/tracer/otelc.yaml` use the same three rules.

## Routers and servers

Reuse the contrib from the hook instead of copying the orchestrion template, which is usually a
copy of the contrib that has drifted from it (`contrib/gorilla/mux/otelc/`):

- A before hook on the library's `ServeHTTP` starts the span through the contrib, and an after
  hook finishes it. If the contrib only traces inside its own `ServeHTTP`, add a method that starts
  the span and returns the traced writer and request with an `afterHandle` function, and make
  `ServeHTTP` call it (`Router.BeforeHandle` in `contrib/gorilla/mux/mux.go`). If the contrib can
  only build its wrapper around a new object, add a `Wrap` function that takes an existing one, and
  make the constructor call it.
- The handlers run in the original call, never in the hook. The before hook passes the traced
  writer and request on with `SetParam` and keeps `afterHandle` with `SetData`, and the after hook
  calls `afterHandle`. The after trampoline is deferred, so it also runs when a handler panics, and
  it does not stop the panic.
- The contrib's `ServeHTTP` calls the hooked method, so the hook would trace the request again. The
  contrib's own `ServeHTTP` marks the request with the object when `instrumentation.OtelcEnabled()`
  is true, and the hook lets a marked call through. The check keeps the cost out of plain builds.
  Put the mark at the top of the function, before any ignore check, so ignored requests are not
  traced by the hook either. This also gives one span, not two, for an object the application wrapped with the
  contrib itself.
- Keep the contrib's per-router config in a side table, as described above.

Tests in `_integration/<name>/`:

- A handler that panics with `http.ErrAbortHandler` runs once, and the caller recovers the panic
  (`gorilla_mux/panic.go`).
- A router wrapped with the contrib gives an exact span count. If orchestrion still reports two
  spans there, skip the test under orchestrion and say why (`gorilla_mux/contrib_router.go`).
