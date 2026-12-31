# Orchestrion

Orchestrion is how dd-trace-go supports compile-time auto-instrumentation: a user gets tracing
without editing their code. It is a separate project
([github.com/DataDog/orchestrion](https://github.com/DataDog/orchestrion)) that uses Aspect-Oriented
Programming and the Go `toolexec` mechanism to rewrite Go source at build time, inserting
instrumentation driven by each integration's `orchestrion.yml`. New integrations must support it.
This guide covers how to add Orchestrion support to an integration; for building the integration
itself, see [INTEGRATIONS.md](./INTEGRATIONS.md).

Within dd-trace-go, Orchestrion lives in a few places:

- [`orchestrion/`](../orchestrion/): the generated list of all supported integrations.
- [`internal/orchestrion/`](../internal/orchestrion/): internal support and the integration test
  suite ([README](../internal/orchestrion/_integration/README.md)).
- [`contrib/`](.): each integration's own `orchestrion.yml`.

References:

- **User guide** (using Orchestrion in a project):
  [datadoghq.dev/orchestrion/docs/getting-started](https://datadoghq.dev/orchestrion/docs/getting-started/).
- **Contributor guide** (each join point and advice, and when to use them):
  [datadoghq.dev/orchestrion/contributing/aspects](https://datadoghq.dev/orchestrion/contributing/aspects/).
- **JSON schema** (machine-readable list of every join point and advice; what editors validate
  `orchestrion.yml` against):
  [datadoghq.dev/orchestrion/schema.json](https://datadoghq.dev/orchestrion/schema.json), source at
  `internal/injector/config/schema.json` in the Orchestrion repo. Prefer this for the exact, current
  set of options.
- **Existing examples**: the `contrib/*/orchestrion.yml` files in this repo.

## orchestrion.yml

An `orchestrion.yml` has a `meta` section and an `aspects` section. `meta` is required and must have a
`name` (by convention, the module path of the integration) and a `description`. A file can use
`extends` to load other files in place of, or in addition to, its own `aspects`. Each aspect has an `id`,
a join point (where to act) and advice (what to inject).

Advice templates are rendered with Go `text/template`, where `.` gives access to the matched code and
its surroundings:

- `{{ . }}`: the matched node itself. For `wrap-expression`, this is the expression being wrapped.
- `{{ .AST }}`: the matched syntax node. Which fields exist depends on the node type. For a call
  match (`function-call` or `method-call`) the node is a call expression, so `{{ .AST.Fun }}`,
  `{{ .AST.Fun.X }}` (the receiver, for a `method-call` match) and
  `{{ index .AST.Args 0 }}` (first argument) are available. Orchestrion uses the
  [github.com/dave/dst](https://pkg.go.dev/github.com/dave/dst) library, whose node types mirror the
  standard library [go/ast](https://pkg.go.dev/go/ast); use those references for the full set of
  nodes and fields.
- `{{ .AST.Ellipsis }}`: for a call match, true when the last argument is spread (`f(a, xs...)`).
  Branch on it to rebuild a variadic call, re-emitting each argument with
  `{{ range .AST.Args }}{{ . }}, {{ end }}` or `{{ index .AST.Args N }}`. Rendering the same node
  twice with `{{ . }}` leaves an unresolved placeholder: use `{{ (index .AST.Args N).Copy }}` for
  every further use. Appending an argument after the re-emitted arguments (as
  `append-args` also does) breaks a call whose only argument is a multi-value call, `f(g())`; list
  it as a caveat (users can opt such calls out with `//orchestrion:ignore`), wrap the call in a
  function with the original signature, or adapt the arguments with a generic helper, as
  [connect](./connectrpc.com/connect/orchestrion.yml) does for handler constructors.
- `{{ .Function }}`: the function enclosing the matched node, available when the match is inside a
  function body (for example a `function-body` join point). Its accessors return an error when they
  do not apply: `{{ .Function.Receiver }}` fails if the function is not a method, and
  `{{ .Function.Argument 0 }}` fails if there is no such argument. It also has `Name` and `Result`.
  `{{ .Function.ArgumentOfType "context.Context" }}` and `ResultOfType` return the name of the first
  argument or result of that type. If no argument or result has that type, they return an empty
  string, not an error. Use `{{ if }}` to check the value before you use it. `ArgumentOfType` matches
  a declared type exactly, while `ArgumentThatImplements` matches any argument whose type implements
  the given interface — `{{ .Function.ArgumentThatImplements "context.Context" }}` finds a context
  argument even when the caller passes a concrete type of its own.
- `{{ .DirectiveArgs "name" }}`: the arguments of a matching directive comment.
- `{{ Version }}`: the version of Orchestrion weaving the build, as a plain function call.

For the full set of join points and advice and when to use each, see the schema and contributor guide
above. For patterns to copy, read the existing `contrib/*/orchestrion.yml` files. Keep the code you
inject in an advice as minimal as possible, and use only public, exposed APIs.

## Common patterns

Read the referenced `orchestrion.yml` files for the full aspect code.

- **Wrap a constructor call.** For a hook, middleware, or interface wrapper, wrap the call
  (`wrap-expression`) so it still returns the same value. See
  [redis.v9](./redis/go-redis.v9/orchestrion.yml), [gin](./gin-gonic/gin/orchestrion.yml),
  [chi.v5](./go-chi/chi.v5/orchestrion.yml).
- **Wrap a method call on a concrete library type.** When the integration exposes free functions
  taking the library's own types, swap `receiver.Method(args...)` one-to-one with `wrap-expression`
  and a `method-call` join point. Unlike `function-call`, it matches on the receiver's
  fully-qualified type, so same-named methods on other types do not match, and an optional `match`
  field selects pointer or value receivers. The receiver expression is `{{ .AST.Fun.X }}`. See
  [amqp091-go](./rabbitmq/amqp091-go/orchestrion.yml),
  [streadway/amqp](./streadway/amqp/orchestrion.yml) and
  [aerospike](./aerospike/aerospike-client-go.v7/orchestrion.yml).
- **Replace a constructor.** When you provide a drop-in with the same signature and return type, swap
  the call one-to-one (`replace-function`). See [database/sql](./database/sql/orchestrion.yml)
  (`sql.Open`, `sql.OpenDB`) and [pgx.v5](./jackc/pgx.v5/orchestrion.yml).
- **Add to variadic options.** When the matched call can spread a caller's slice (`f(opts...)`),
  never write into that slice: other slices of the caller may share its backing array, and
  concurrent calls would race. Since Orchestrion v1.15.0, which `orchestrion/all` requires,
  `append-args` appends to a copy of a spread slice and no longer writes into the caller's
  ([DataDog/orchestrion#929](https://github.com/DataDog/orchestrion/pull/929)). Releases up to
  v1.14.0 still write into it, and users who import integrations individually may still weave with
  one of them. Prefer a `wrap-expression` that combines the options, which leaves the slice
  untouched with every Orchestrion version: wrap them with a library combinator, as
  [connect](./connectrpc.com/connect/orchestrion.yml) does with `connect.WithClientOptions` and
  `connect.WithHandlerOptions`, or use a same-signature wrapper that copies the slice, as
  [connect.v2](./connectrpc.com/connect.v2/orchestrion.yml) does. If you use `append-args`, its
  `type:` must be the variadic element type, or spread calls fail to compile.
- **Grab the surrounding context.** Some calls take no `context.Context` (for example `http.Get`,
  `http.Post`). An aspect can pull a context from the enclosing function with
  `.Function.ArgumentOfType "context.Context"`, falling back to
  `.Function.ArgumentThatImplements "context.Context"` when the argument is a caller-defined
  implementation of the interface (or from a `*http.Request` via its `Context()`) and thread it
  into the traced call, so context propagates even where the original call has no context argument.
  See the `Get|Head|Post|PostForm` aspect in [net/http](./net/http/orchestrion.client.yml) and the
  `Publish` aspect in [streadway/amqp](./streadway/amqp/orchestrion.yml).
- **Modify library code.** Instead of wrapping from the outside, inject tracing into the library's
  own functions and types (`add-struct-field`, `function-body`, `prepend-statements`). Choose this
  when the library has no hook and cannot be wrapped safely (the concrete-wrapper case in
  [INTEGRATIONS.md](./INTEGRATIONS.md) section 3.5), or simply when modifying the library is easier
  and more complete than instrumenting from the outside. `net/http` chose this: instrumenting the
  library's own request handling was simpler than enumerating every way an `http.Server` or handler
  can be built.

  The injected library-side code needs to call your tracing logic, which lives in a helper package.
  There are two ways to reach it without an import cycle:
  - **Shared package (the clean approach).** Write the helper so it does not import the library, using
    its own adapter interfaces, and have the injected code import it normally. No cycle, and the
    package is reusable across contribs. See
    [kafkatrace](./confluentinc/confluent-kafka-go/kafkatrace), shared by the
    [kafka](./confluentinc/confluent-kafka-go/kafka/orchestrion.yml) and
    [kafka.v2](./confluentinc/confluent-kafka-go/kafka.v2/orchestrion.yml) contribs.
  - **`go:linkname` (when that is not possible).** If the helper must import the library you are
    injecting into, a normal import back would cycle. Reference the symbol with `go:linkname`
    (`inject-declarations` with `links:`) instead, which links at build time with no import. See
    [net/http](./net/http/orchestrion.client.yml), whose helper uses `*http.Request` and therefore
    imports `net/http`.

  Rule of thumb: if the helper can be written without importing the library, use a shared package and
  a normal import. Use `go:linkname` only when the helper must import the library.

## Avoiding circular imports

Orchestrion weaves aspects into every package it compiles, including the library you are
instrumenting and the package where the matched function is declared, with no automatic exclusion
for it. So you must guard against the cycle yourself. See
[internal/toolexec/aspect/specialcase.go](https://github.com/DataDog/orchestrion/blob/main/internal/toolexec/aspect/specialcase.go)
for the current list of special-cased packages.

This matters because libraries call their own constructors internally. `chi.NewRouter` returns
`chi.NewMux()`, so an aspect matching `chi.NewMux` also matches that call inside package `chi`.
Weaving there makes chi import your contrib, and your contrib imports chi, so the build fails with an
import cycle.

Guard against it by excluding the library's own packages from the join point with `not`, which
matches any node its join point does not match. Combine the join points with:

- `all-of`: matches a node only if every listed join point matches it.
- `one-of`: matches a node if any listed join point matches it, for example any of a library's
  constructors (the `Handler` aspect of [connect](./connectrpc.com/connect/orchestrion.yml)).
- `import-path`: matches every node of the package with exactly that import path. It does not match
  subpackages, so exclude each package that calls the matched function.

For example, [connect.v2](./connectrpc.com/connect.v2/orchestrion.yml) matches `NewClient` calls
outside the library:

```yaml
join-point:
  all-of:
    - function-call: connectrpc.com/connect/v2.NewClient
    - not:
        import-path: connectrpc.com/connect/v2
```

See also [chi](./go-chi/chi/orchestrion.yml) (excludes `github.com/go-chi/chi` and its `middleware`
subpackage) and the `Get|Head|Post|PostForm` aspect in [net/http](./net/http/orchestrion.client.yml)
(excludes `net/http`). The other cycle case, where injected code calls a helper whose package would
import back, is handled with `go:linkname` (see the modify-library-code pattern above).

## Context propagation and goroutine-local storage (GLS)

Auto-instrumentation links spans into a trace by propagating the active span through the call chain.
There are two mechanisms, and understanding them shapes how you instrument a library.

- **`context.Context` (preferred).** When code threads a `context.Context`, the tracer carries the
  active span in it, and `tracer.StartSpanFromContext` makes the new span a child of the one found in
  the context. Whenever the library gives you a context, propagate through it.
- **Goroutine-local storage (GLS), a fallback.** Many call sites do not pass a `context.Context`. For
  those, Orchestrion uses GLS to forward the active span implicitly within a goroutine.

### What GLS is

GLS is a per-goroutine storage slot. When a build is compiled with Orchestrion, it weaves a field
(`__dd_gls_v2`) onto the Go runtime's goroutine struct (`runtime.g`) and reaches it through
`go:linkname` (see `internal/orchestrion/gls.orchestrion.yml`). The tracer keeps a stack of context
values there, such as the active span. It is active only under Orchestrion. In a normal build the GLS
is inert and everything falls back to plain `context.Context`.

### What it does

- Starting a span pushes it onto the current goroutine's GLS (woven into the tracer's
  `ContextWithSpan`).
- `tracer.SpanFromContext` reads the GLS when the explicit context chain has no active span (woven
  into `SpanFromContext`). This lets a span created upstream be found downstream even across call
  sites that do not pass a context, which is what makes auto-instrumentation work without editing
  user code.
- Explicit context wins: a span found in the `context.Context` chain takes priority, and the GLS is
  only the fallback.

GLS is a tracer-internal mechanism (see the caveat in `gls.orchestrion.yml`) and not a public API.
Integration authors normally do not touch it directly: use `context.Context` and the tracer's
context-aware helpers, and the tracer plus Orchestrion manage the GLS for you.

### Limitation: spans that never finish

A span leaves the GLS when it finishes. A span that never finishes stays on the GLS of its goroutine
until an enclosing span on the same goroutine finishes or the goroutine exits. Until then, a span
that starts on that goroutine without a span in its context takes the open span as parent, and the
trace of the open span cannot complete. Datadog and OpenTelemetry spans behave the same. Fix the
leak where the span starts: end every span. The
[gls-unfinished](../internal/orchestrion/_integration/gls-unfinished) suite shows this behavior.

### Limitation: goroutine boundaries

The GLS is per-goroutine, so a value on it does not follow work onto a new goroutine. If a span lives
only on the GLS (no explicit context carries it) and the code starts a goroutine, a span created
there is not linked to it:

```go
parent, ctx := tracer.StartSpanFromContext(ctx, "op") // parent is on this goroutine's GLS
go func() {
    // New goroutine: the GLS does not carry parent. With no context holding the
    // span, this starts a new, disconnected trace.
    child, _ := tracer.StartSpanFromContext(context.Background(), "child")
    child.Finish()
}()
```

Pass the explicit `context.Context` across the goroutine to keep the link:
`tracer.StartSpanFromContext(ctx, "child")`. When instrumenting a library that hands work to other
goroutines, rely on context-based propagation, not the GLS.

For propagating context across process boundaries (distributed tracing), see the context propagation
section in [INTEGRATIONS.md](./INTEGRATIONS.md).

## OpenTelemetry API bridge

With `DD_TRACE_OTEL_ENABLED=true`, an Orchestrion build links the OpenTelemetry trace API to the
tracer. `ddtrace/tracer/doc.go` describes the behavior. Two aspect files do the weaving:

- `ddtrace/opentelemetry/orchestrion.yml` weaves `go.opentelemetry.io/otel`:
  `trace.SpanFromContext` and the global tracer call the bridge in `ddtrace/opentelemetry/bridge.go`
  through `go:linkname`. The aspects read private OpenTelemetry identifiers. Their
  `meta.description` names them and the tested otel version.
- `ddtrace/tracer/otel-bridge.orchestrion.yml` weaves the tracer, so that the span pool does not
  reuse a span that the bridge pinned. The plain-Go part is in `ddtrace/tracer/otel_bridge.go`.

The `otel_api`, `otel_api_provider`, and `otel_api_disabled` suites in
`internal/orchestrion/_integration` test the woven behavior. See
[Integration tests](#integration-tests).

## Integration tests

Auto-instrumentation is verified by the tests under
[internal/orchestrion/_integration](../internal/orchestrion/_integration). See its
[README](../internal/orchestrion/_integration/README.md) for how to write and run these tests.

Some feature-owned acceptance tests live with their owning integration instead, when they need a
specialized harness rather than the shared trace scenario runner. For example, CI Visibility's ITR
coverage backfill fixture lives under
[internal/civisibility/integrations/gotesting/fixtures/itrbackfill/orchestrion](../internal/civisibility/integrations/gotesting/fixtures/itrbackfill/orchestrion)
and imports only the Go `testing` integration. It adds no new aspect or integration.

- A test is a `TestCase` with `Setup`, `Run`, and `ExpectedTraces`.
- Name the base case `TestCase`. For several cases in one package, keep the `TestCase` prefix, for
  example `TestCaseSubrouter`. The generator registers every type whose name starts with `TestCase`.
  Put each distinct calling pattern in its own test case.
- The application code must not use the integration (contrib) package. Auto-instrumentation is what
  should add it, and that is what the test verifies. The code may import dd-trace-go's tracer to
  create a manual root span for the test.
- `ExpectedTraces` is a partial match, not a full one: it checks that the spans you list appear and
  ignores the rest. Make the assertions as complete as you can, asserting every span the trace should
  contain. To also check how many spans there are, implement `ExpectedSpanCount`, which returns the
  number of spans the run produces: the harness then fails when it receives a different number, and
  matches each listed span to a different received span, so a span listed n times under a parent
  must occur n times there.
- Write one file per distinct calling convention the library supports, and one per reported-issue
  regression. This exercises the join-point matchers and catches build breaks at compile time. The
  [integration-test README](../internal/orchestrion/_integration/README.md) lists the conventions
  and example files.

New `TestCase` types are not run by the test runner until the generated test files are regenerated.
After adding a `TestCase` or editing any `orchestrion.yml`, run `make generate`, which regenerates the
generated tests and `orchestrion/all`. CI fails if these are out of date.
