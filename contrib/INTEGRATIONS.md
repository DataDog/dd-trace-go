# Authoring an integration

This guide covers how to build a new dd-trace-go integration (a "contrib"): a package that
instruments a third-party or standard library. Instrumentation here means observing the library's
operations, such as network calls, database queries, and request handling, and producing Datadog
spans for them, without changing what the library does. For the higher level contrib overview, see
[README.md](./README.md). It links to the list of supported integrations.

A good integration:

1. Traces the operations that matter in the target library.
2. Supports compile-time auto-instrumentation.
3. Follows the conventions below, so it behaves consistently with every other integration.

## 1. Analyze the library

Before writing code, understand what to trace and how the library lets you hook in.

- Pick the operations worth a span: network or RPC calls, database queries, message publish and
  consume, incoming request handling. Skip pure in-process helpers.
- Decide the `span.kind` for each operation: `client`, `server`, `producer`, or `consumer`. Omit the
  tag when the value would be `internal` (the default).
- Note any operation that crosses a process boundary. Those need trace context propagation, see
  [Context propagation](#8-context-propagation).
- Identify the library's public API shape, which decides the interception pattern in
  [section 3](#3-interception-patterns):
  - Does it expose a native hook, callback, observer, or middleware chain?
  - Does it return its objects through an interface, or a concrete struct?

## 2. Package path, module, and files

### Path

The integration lives at `contrib/<path>`, where `<path>` mirrors the import path of the package
being instrumented:

- Standard library: use the import path unchanged. `net/http` becomes `contrib/net/http`.
- Hosted on GitHub (`github.com/<owner>/<repo>`): drop the `github.com/` host. `github.com/gorilla/mux`
  becomes `contrib/gorilla/mux`.
- Hosted elsewhere: use the full import path. `google.golang.org/grpc` becomes
  `contrib/google.golang.org/grpc`.

### Version suffix

The suffix depends on how the instrumented library is versioned.

Libraries using Go modules:

- **v0 or v1** (the import path has no `/vN` element): no suffix. `github.com/gorilla/mux` (v1)
  becomes `contrib/gorilla/mux`.
- **v2 or higher** (the import path contains a `/vN` element): drop the `/vN` element and add it as a
  `.vN` suffix on the path element that carried it; keep any subpackage path after that unsuffixed.
  `github.com/redis/go-redis/v9` becomes `contrib/redis/go-redis.v9`, and
  `go.mongodb.org/mongo-driver/v2/mongo` becomes `contrib/go.mongodb.org/mongo-driver.v2/mongo`: the
  suffix lands on `mongo-driver`, the element that carried `/v2`, not on the trailing `mongo`
  subpackage.

Libraries not using Go modules (consumed through a pseudo-version like `v0.0.0-<date>-<hash>`): treat
as v0, no suffix. `github.com/bradfitz/gomemcache` becomes `contrib/bradfitz/gomemcache`.

The Go package name is the same as the original instrumented library, for example `package redis`.

### Module

Each integration is its own Go module. Put `go.mod` and `go.sum` at the root of the integration
directory. The module path is:

```
github.com/DataDog/dd-trace-go/contrib/<path>/v2
```

The trailing `/v2` is dd-trace-go's own major version. It is on every contrib module and is separate
from the `.vN` library suffix above. For example, `contrib/gorilla/mux` has module
`github.com/DataDog/dd-trace-go/contrib/gorilla/mux/v2`.

Local dependencies (`dd-trace-go/v2` and other contrib modules) live in this repo and are not fetched
from a released version, so each `go.mod` needs a `replace` directive pointing at the module's
relative path. Do not write these by hand. First register the module in the workspace with
`go work use ./contrib/<path>`, which `make fix-modules` does not do for you. Then run
`make fix-modules`: it adds the `replace` directives, tidies every module, and updates
`go.work.sum`. A new module must be in `go.work` before `fix-modules` runs, or its `go mod tidy`
step fails.

### Files

- Config and functional options go in `option.go`.
- Name the main file after the library package, for example `redis.go`.
- `example_test.go` holds the godoc examples, see [Testing](#10-testing).
- `orchestrion.yml` and the `otelc/` module define auto-instrumentation, see
  [section 9](#9-auto-instrumentation).
- `manifest.yaml` describes what the integration instruments, see [MANIFESTS.md](./MANIFESTS.md).
- Keep the number of files small. Split further only along clear boundaries, for example a client and
  a server file (`net/http`), or producer and consumer files (messaging libraries).
- Put tests next to the code they cover. Tests for `foo.go` go in `foo_test.go`.

## 3. Interception patterns

Prefer the first pattern that fits the library. The deciding factor is the library's API shape.
Patterns higher in this list are easier to maintain and cheaper to auto-instrument.

### 3.1 Native hook or observer (most preferred)

The library calls back into an object you register. The client type is untouched.

```go
func WrapClient(client redis.UniversalClient, opts ...ClientOption) {
    cfg := new(clientConfig)
    defaults(cfg)
    for _, fn := range opts {
        fn.apply(cfg)
    }
    client.AddHook(&datadogHook{...})
}
```

### 3.2 Native middleware or interceptor chain

Register one link in the library's own chain.

```go
router.Use(muxtrace.Middleware())               // gin, chi, echo, fiber
grpc.NewServer(grpc.ChainUnaryInterceptor(...))  // gRPC
```

### 3.3 Constructor replacement (fixed return type)

Use this when the library's constructor returns a type you cannot change, such as `database/sql`
always returning `*sql.DB`. Provide a drop-in function with the same signature as the original
constructor plus the integration's options, returning the same type, and attach tracing underneath.

```go
// Open has the same signature as sql.Open, with added tracing options,
// and returns the same *sql.DB.
func Open(driverName, dataSourceName string, opts ...Option) (*sql.DB, error)
```

The signature and return type are unchanged, so the calls can be replaced one-to-one for
auto-instrumentation.

### 3.4 Interface-returning wrapper

When the object flows through the library's own interface, return that interface, not a concrete type.

```go
func WrapHandler(h http.Handler, service, resource string, opts ...Option) http.Handler
func WrapSyncProducer(cfg *sarama.Config, p sarama.SyncProducer, opts ...Option) sarama.SyncProducer
```

The return type is unchanged, so it is safe for auto-instrumentation.

### 3.5 Concrete-type wrapper (last resort)

Use this only when the other patterns are not possible, either because the library does not expose
them, or because the tracing you need cannot be done through them. A struct embeds the original and
returns a concrete `*tracedX`.

```go
type Router struct {
    *mux.Router
    config *routerConfig
}
func WrapRouter(router *mux.Router, opts ...RouterOption) *Router
```

This pattern is unsafe for auto-instrumentation. The wrapper changes the return type, so
auto-instrumentation cannot swap the constructor call: returning a different type than the original
breaks any code that uses the result. When a library only supports this pattern, its
auto-instrumentation must be done on the library side, skipping the wrapper and injecting the tracing
logic directly into the library's own types.

## 4. Entrypoints and functional options

Entrypoints are the public functions that install the integration (`WrapClient`, `NewClient`,
`Middleware`, `Register`, and so on). They all take variadic functional options.

Standard shape:

```go
type clientConfig struct {
    serviceName   string
    serviceSource string
    // ...
}

// Option describes an option for this integration.
type Option interface {
    apply(*clientConfig)
}

// OptionFn is a functional option.
type OptionFn func(*clientConfig)

func (fn OptionFn) apply(cfg *clientConfig) { fn(cfg) }

// defaults sets defaults; options are applied on top.
func defaults(cfg *clientConfig) { /* ... */ }
```

Most integrations implement these two options. There are exceptions, for example a log-correlation
integration that starts no spans.

- `WithService(name string)`: sets the service name and records its source, see
  [Spans, tags, and naming](#5-spans-tags-and-naming).
- `WithCustomTag(key string, value any)`: attaches a custom tag to spans.

Add other options as the integration needs them. Common examples across existing integrations:

- `WithResourceNamer`: customize how the span resource name is derived, for example per HTTP route.
- `WithSpanOptions`: attach extra `tracer.StartSpanOption`s to every span the integration creates.
- `WithIgnoreRequest` (or a similar predicate): skip tracing for operations that match a condition.
- `WithHeaderTags`: record specific HTTP headers as span tags.

## 5. Spans, tags, and naming

### Required tags

Every span must set:

- `span.kind` (`ext.SpanKind`), unless the value is `internal`. See
  [span_kind.go](../ddtrace/ext/span_kind.go).
- `component` (`ext.Component`): the canonical package path, which is the value of the integration's
  `instrumentation.Package<Name>` constant. Cast it to `string`, or the tracer won't attribute the
  span to the integration.

```go
tracer.Tag(ext.SpanKind, ext.SpanKindClient),
tracer.Tag(ext.Component, string(instrumentation.PackageRedisGoRedisV9)),
```

### Service name

New integrations use the global service name (`DD_SERVICE`) and not the older naming-schema machinery.

- Register the integration in `packages.go` with no `naming` map, see
  [Register the integration](#7-register-the-integration).
- Call `instr.ServiceName(instrumentation.ComponentDefault, nil)`. With no `naming` entry, this
  returns `DD_SERVICE`.

```go
func defaults(cfg *clientConfig) {
    cfg.serviceName = instr.ServiceName(instrumentation.ComponentDefault, nil)
    cfg.serviceSource = string(instrumentation.PackageMyLib)
}
```

### Service source

Alongside the service name, the integration records where that name came from. This is stored on the
span as the `_dd.svc_src` meta tag (`ext.KeyServiceSource`), so Datadog can tell whether the service
name is the integration's default, a value set through `WithService`, or another source.
`instrumentation.ServiceNameWithSource(name, source)` returns a `tracer.StartSpanOption` that sets
both the service name and the source tag. Pass it when you create spans in the integration:

```go
span, ctx := tracer.StartSpanFromContext(ctx, "mylib.request",
    instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
)
```

The default source is the package name, `string(instrumentation.Package<Name>)`. `WithService`
overrides it to `instrumentation.ServiceSourceWithServiceOption` (the value `"opt.with_service"`), so
a service name set explicitly by the user is distinguishable from the default.

### Operation name

Hardcode the operation name as a string literal when you start the span. For new integrations, do not
call `instr.OperationName` and do not add `buildOpName` builders to the integration's entry in
`instrumentation/packages.go`.

```go
span, ctx := tracer.StartSpanFromContext(ctx, "mylib.request", startOpts...)
```

### Truncating tag values

Tag values must be valid UTF-8. To cap a tag such as a query or a request body at a byte limit, use
`instrumentation.TruncateUTF8(s, limit)` rather than `s[:limit]`, which can split a multi-byte
character.

### Tag performance

#### Favor a cached `StartSpanConfig` and `WithTags` over per-operation `Tag` closures

Every `tracer.Tag(k, v)` call (and the wrappers built on it: `ServiceName`, `ResourceName`, `SpanType`, `AnalyticsRate`, `Measured`) allocates a new closure. In a span-start call issued once per request or message, calling several of these on every span rebuilds the same closures every time. There are two independent tools for this, matched to whether a tag's value is invariant for the object's lifetime or differs on every call — pick the wrong one and you either miss the optimization or pay for one that doesn't apply:

- **Tags that never change between calls** (`component`, `span.kind`, a client's configured service name, `db.system`, ...): build them **once**, when the client/hook is constructed, with `tracer.NewStartSpanConfig(...)`, and apply the result on every span with `tracer.WithStartSpanConfig(cfg)`. See [MIGRATING.md](../MIGRATING.md#newstartspanconfig-withstartspanconfig-newfinishconfig--withfinishconfig) for the mechanics.
- **Tags that differ on every call** (a resource name, a message offset, a Kafka partition, ...) cannot be hoisted into that cached config — build them where the call happens. If it's a single dynamic tag, plain `Tag(k, v)` is simplest. If a call site sets **two or more** dynamic tags, gather them into a `map[string]any` and set them in one call with `tracer.WithTags(tags)` instead of one `Tag()` call per entry. `WithTags` copies the map's entries into the span's tag map — it never retains or mutates the map you pass in, so the same map can be safely reused or discarded by the caller.
- Do **not** reach for `NewStartSpanConfig` as a substitute for `WithTags` on the per-call path. `NewStartSpanConfig` is a build-once-reuse-many tool (see its doc comment); constructing one fresh on every call adds a `StartSpanConfig` allocation on top of the same per-tag closures `WithTags` avoids, for no benefit (measured below).

**Ordering is a correctness requirement, not a style preference.** At least one `Tag`/`WithTags` call must precede `WithStartSpanConfig(cachedBase)` in the option list — never call `WithStartSpanConfig(cachedBase)` as the *first* tag-setting option (one exception follows below):

```go
// Correct: a dynamic tag call runs before the cached base.
tracer.StartSpanFromContext(ctx, "op.name",
    tracer.WithTags(map[string]any{ext.ResourceName: name}),
    tracer.WithStartSpanConfig(cachedBase),
)
```

`WithStartSpanConfig`'s tag merge *aliases* the base config's `Tags` map onto the span's live config when that config doesn't have one yet, instead of copying it. If `WithStartSpanConfig(cachedBase)` is the first tag-setting option, the live config's tags map *is* `cachedBase`'s map, and the next `Tag`/`WithTags` call mutates the cached, shared base in place — corrupting every future span built from it. `TestWithStartSpanConfigAliasesCachedBaseWhenCalledFirst` in `ddtrace/tracer/option_test.go` reproduces this concretely.

Once a `Tag`/`WithTags` call has run first, the live tags map is a fresh, distinct map, and `WithStartSpanConfig(cachedBase)` copies the base into it instead of aliasing it. From that point on, a *further* `Tag`/`WithTags` call is both safe and useful: it can run *after* `WithStartSpanConfig(cachedBase)` to override a cached tag on key collision, which is otherwise impossible, since the cached base wins collisions during its own merge. This is how per-message custom tags (`WithConsumerCustomTag`/`WithProducerCustomTag` in `contrib/IBM/sarama` and `contrib/confluentinc/confluent-kafka-go/kafkatrace`) are guaranteed to win over the cached static tags:

```go
// Also correct: a second WithTags call after the cached base, so a
// caller-supplied custom tag overrides a same-key cached tag.
tracer.StartSpanFromContext(ctx, "op.name",
    tracer.WithTags(dynamicTags),        // non-nil tags map before the base
    tracer.WithStartSpanConfig(cachedBase),
    tracer.WithTags(customTags),         // wins over cachedBase on collision
)
```

**The one exception: a cached config that holds every start tag.** When a span's start tags are all known ahead of time, including the dynamic ones (for example cached per RPC method, as `startTags` in `contrib/connectrpc.com/connecttrace/spans.go` does), its cached `WithStartSpanConfig` may come first, provided that no option after it sets tags. The span's config then holds the cached map itself, which the tracer only reads, so the span allocates no tag map: in connecttrace, that is 25 allocs per span instead of 30 with a per-call map placed first. Spans that a user option, such as a `WithSpanOptions` or `WithCustomTag`, could add tags to must not use it, and a test must check that the cached maps are unchanged after spans have started and been tagged.

**Measured cost** (`BenchmarkTagsVsWithTags` in `ddtrace/tracer/option_test.go`; allocs/op — the stable, hardware-independent signal, unlike ns/op which was noisy on the measuring machine). `n` is the number of dynamic tags set per call, taken from real contrib call sites: n=1 is rueidis/valkey's default case, n=2 is the same with their opt-in raw-command tag, n=4 is franz-go/kafka-go/sarama's consumer spans, n=6 is mongo-driver's `Started` handler with query capture:

| n dynamic tags | no caching at all (pre-migration) | `Tag()` × n + cached base | `WithTags` + cached base |
| -: | -: | -: | -: |
| 1 | 31 | 26 | 24 |
| 2 | 32 | 27 | 24 |
| 4 | 37 | 33 | 27 |
| 6 | 41 | 37 | 29 |

Caching the static base pays off immediately (31→26 allocs at n=1). `WithTags` saves a further 2 allocs over plain `Tag()` calls even at n=1, growing to 8 fewer allocs (22%) at n=6 — so the more dynamic tags a call site sets, the more it has to gain from batching them into one `WithTags` call.

Sample PR: <https://github.com/DataDog/dd-trace-go/pull/5007>

## 6. Choosing tag names

When you need a tag, choose in this order:

1. An existing `ext.*` constant. See [ddtrace/ext](../ddtrace/ext) and use it.
2. A concept with an OpenTelemetry semantic convention. Use the OTel name, for example `db.system`,
   `messaging.*`, `network.*`, `rpc.*`, `server.address`. See the
   [semantic conventions](https://github.com/open-telemetry/semantic-conventions/tree/main/docs).
3. A niche tag with no `ext` constant. Use a literal namespaced by the library, as existing
   integrations do for library-specific details, for example `vault.namespace` in
   `contrib/hashicorp/vault`.

When the codebase has more than one name for the same concept, prefer the OTel Semantic Conventions
name.

## 7. Register the integration

1. Every integration loads instrumentation telemetry in an `init`:

```go
var instr *instrumentation.Instrumentation

func init() {
    instr = instrumentation.Load(instrumentation.PackageMyLib)
}
```

2. Add the package to [instrumentation/packages.go](../instrumentation/packages.go): a
   `Package<Name>` constant and a `packages` map entry with `TracedPackage` and `EnvVarPrefix`. Do
   not add a `naming` map, see [Service name](#5-spans-tags-and-naming).

3. Add the traced package's import path, the same value used for `TracedPackage` in step 2 (not the
   contrib module path), to `contribIntegrations` in
   [ddtrace/tracer/option.go](../ddtrace/tracer/option.go). This is how the tracer reports the
   integration as imported, for example in startup logs and integration telemetry.

## 8. Context propagation

For operations that cross a process boundary, propagate trace context over the transport. Inject the
active span's context on the sending side and extract it on the receiving side, using a carrier that
adapts the transport's key and value channel to `tracer.TextMapWriter` and `tracer.TextMapReader`.

```go
// sending side
tracer.Inject(span.Context(), carrier)

// receiving side
sctx, err := tracer.Extract(carrier)
```

Carriers for common transports:

- HTTP: `tracer.HTTPHeadersCarrier(req.Header)` over an `http.Header`.
- gRPC: a carrier over `metadata.MD`, see `MDCarrier` in the grpc contrib.
- Message queues (kafka, sarama): a carrier over the message headers, see the kafka and sarama
  contribs.

## 9. Auto-instrumentation

New integrations must support compile-time auto-instrumentation, so users get tracing without editing
their code. dd-trace-go supports two tools, Orchestrion and otelc, and new integrations must support
both. Design your integration with them in mind: favor patterns 3.1 through 3.4 over 3.5. Writing
the `orchestrion.yml` file is covered in [ORCHESTRION.md](./ORCHESTRION.md), and the otelc rules and
hooks in [OTELC.md](./OTELC.md). The mandatory integration tests run under both tools.

## 10. Testing

- Aim for about 90% coverage.
- Write table-driven tests: one test function per functionality, with a sub-test (`t.Run`) per case
  or scenario.
- Godoc examples in `example_test.go`, using Go's testable-example naming so they render in godoc:
  - Always provide a package-level example named exactly `Example`, showing typical setup and use.
  - Function and method examples (`ExampleNew`, `ExampleClient_Get`) are optional. Add one only when
    a specific function or method has a detail worth showing. Extra examples for the same target use
    a lowercase suffix, for example `ExampleNew_withService`.
  - `// Output:` only when output is deterministic (omit for examples that print IDs or other
    nondeterministic values).
- For databases and similar systems that need a running dependency, start it with the testcontainers
  helpers in [instrumentation/testutils/containers](../instrumentation/testutils/containers). Use
  them for both the contrib's own tests and the auto-instrumentation integration tests
  (`internal/orchestrion/_integration`). If the service is
  not covered yet, add a helper there, and for the `_integration` tests on CI, add an entry to
  `internal/orchestrion/_integration/ci-services.json`.

## 11. Before you open a PR

Run these in order and commit every change they produce. CI fails on a non-clean `git diff`.

1. For a new contrib module, run `go work use ./contrib/<path>` first (`make fix-modules` will
   fail to tidy a module that isn't in `go.work` yet). Then run `make fix-modules`. Adds replace
   directives, tidies modules, updates `go.work.sum`.
2. `make generate`. Regenerates the auto-instrumentation artifacts and generated tests. Run it after
   `fix-modules`. If it changes a `go.mod`, run `make fix-modules` again.
3. `make lint` and `make format`.
4. Run your integration's unit tests, for example `go test ./contrib/net/http/...`.
5. Run the auto-instrumentation integration tests for your integration, under both tools. For
   example, for net/http:

   ```
   cd internal/orchestrion/_integration
   go run github.com/DataDog/orchestrion go test ./net_http/...
   otelc go test ./net_http
   ```

   Use the otelc CLI at `OTELC_VERSION` from `.github/workflows/otelc.yml`.

6. Check the suite list for `contrib/<name>` in `.github/ci-components.yml` under
   `integration-suites.modules`. If the parent module has no suites, add a non-empty list there,
   or add an explicit entry for the hook module if the parent keeps a deliberate empty list.
   For a standard `contrib/<name>/otelc` with a non-empty parent list, do not edit the file.
   CI derives the `otelc-integrations` path from `contrib/<name>/otelc/go.mod`, and the hook module
   inherits the parent's suite list. Add an explicit entry for a hook module without a parent
   `go.mod`, such as `contrib/os/otelc`, or to override the inherited list. Add suites outside
   `contrib/` without a `*/otelc` entry to `integration-suites.otelc-extra-suites`. Do not edit
   `.github/workflows/otelc.yml`. See [Wiring the module in](./OTELC.md#wiring-the-module-in).
7. If you added or changed a `manifest.yaml`, validate it against the public v1 JSON Schema. CI does
   not do this for you. See [Validate a manifest](./MANIFESTS.md#validate-a-manifest).
8. If a public module (such as `orchestrion/all` or `otelc/all`) requires your new module at the
   base branch `version.Tag`, tag the new module and push the tag. The tag is `<module dir>/<version>`,
   for example `contrib/connectrpc.com/connect.v2/v2.N.0-dev` on `main`. The `Required Module Tags`
   check verifies that the tag exists on `origin` and that its module tree matches the pull request
   head. Wait to push the tag until code review is approved and the module files are final, because
   moving a cached Go module tag breaks checksum checks. Then re-run the check and
   `all-jobs-are-green`. A fork cannot push tags, so a maintainer runs the checker locally from a
   trusted checkout of the base branch after reviewing the pull request and pushes the tag for you.
