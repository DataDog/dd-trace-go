---
name: migrate-orchestrion-to-otelc
description: >-
  Port a dd-trace-go integration's compile-time auto-instrumentation from Orchestrion to otelc
  (OpenTelemetry Go compile-time instrumentation). Use when an integration already has an
  orchestrion.yml and you need equivalent otelc rules plus hooks that produce the same spans.
---

# Migrate an integration from Orchestrion to otelc

Reproduce the behaviour of the integration's `orchestrion.yml` with otelc rules and hooks that call
the existing contrib entrypoints (`WrapClient`, `Middleware`, `Open`, ...). Do not reimplement
tracing. You do not have to mirror each aspect one to one: when otelc has its own way to get the
same behaviour, prefer it.

## Success criterion

The integration's existing tests under `internal/orchestrion/_integration/<name>/` pass built with
otelc instead of Orchestrion, with the same spans.

**Do not edit existing tests or assertions to make the migration pass.** Adding is fine and often
necessary: new cases, and stronger assertions on behaviour that was real but never pinned down
("exactly one span" usually needs a new assertion rather than an edited one).

For each behaviour difference you think you found, in this order:

1. Assert the orchestrion behaviour.
2. Run it under orchestrion. It must pass; if it does not, your reading of the current behaviour is
   wrong.
3. Run it under otelc. A difference argued from the call graph and never run is a guess.

Instrumentation can only be tested in an otelc or orchestrion build, so tests for it go in
`_integration/<name>/`. A `contrib/<name>` unit test with `mocktracer` only covers contrib code the
port adds or changes, such as state exported for the hooks. A hook's own logic can be unit tested
in its module with `hooktest.NewMockHookContext` from `go.opentelemetry.io/otelc/pkg/hook/hooktest`
and a helper that calls the hooks the way the trampolines do: before, then the original call
unless `IsSkipCall`, then the after hook in a `defer` (`serve` in
`contrib/gorilla/mux/otelc/hooks_test.go`).
Check that each test fails when you break what it guards.

## Validation

Run from `internal/orchestrion/_integration`:

1. `otelc go test ./<name>`, and the same suite with `orchestrion go test`. Name the bare package,
   as CI does, not `./<name>/...`.
2. Check what otelc did. A passing suite does not prove the rules are right: it matches spans by
   subset, so it misses extra spans and double wrapping.
   - `.otelc-build/matched.json` lists the rules that apply to each package. A rule with an exact
     `target:` should appear against that package and nowhere else. A call rule whose target is a
     glob such as `**` is listed against every package and file otelc scanned, whether or not a
     call matched, so for those the file says nothing. `[]` means matching ran and matched nothing,
     `null` means it never got that far.
   - `.otelc-build/debug/<pkg>/` holds every file otelc rewrote, with slashes and dots in the
     package path turned into underscores (`net/http` becomes `debug/net_http/`). It is the only
     record of which call sites a `**` rule rewrote. Read each injection and check it is the code
     you meant. With `otelc --debug`, the same directory also gets a `.diff` per file, with one
     section per rule.
   - While a build runs, otelc rewrites the `go.mod`, `go.sum` and tool file of each module it
     reads, and restores them when the build ends. Do not read `git diff` or run
     `make fix-modules` during a run.

Before believing a green run, scan for **skipped** tests and check for a silent failure (see
"Green runs with nothing instrumented" in `gotchas.md`). `harness.Run` fails loudly on an unwoven
build, but the GLS and foundation suites skip themselves.

Before believing a red one, check who owns the missing spans. A suite often asserts spans produced
by another contrib; grep the expected trace for `"component"` values that are not yours. That is a
sequencing problem, not a gap, and the integration is not blocked. Say so, and do not open a PR
until the suite is green.

### Package main and dependency modules

The harness suites never build a `package main`, and only exercise call sites inside the
`_integration` module. Add a test for each case your rules reach:

- **Call-site rules.** Add a harness test case for each constructor or call form the rules wrap,
  and one that calls the library under an import alias, in its own file where the library is only
  imported under the alias (`chi/alias.go`).
- **A `target: main` rule, or a rule that adds an import to the file that holds `main`.** The first
  never fires under `go test`, which builds no `package main`. The second can clash with the
  tracer start rule, which adds `tracer` to that file. Check both in `otelc-autostart`, the one
  test that builds an app with otelc.
- **Dependency modules**, when a call-site rule targets `**`. Such a rule exists to also rewrite
  call sites inside third-party dependencies, as orchestrion does. Every call site in the suites
  belongs to `_integration`, the module being built, so a rule that never reaches a dependency
  passes them anyway. Add a small module under `_integration/internal/<lib>dep/` (module path
  `example.com/<lib>dep`) that calls the library. Add a `TestCaseDependency` that imports and
  calls the module (`chi/dependency.go`). Then run `make fix-modules` to update `_integration/go.mod`.
  Use a separate module, not a package of `_integration`, so the test exercises a dependency.
- **The rules module bringing its contrib into an application**, when a rule adds an import of the
  contrib (`imports:`) or the hook package uses it. The suites can't check this, because
  `_integration/go.mod` requires every contrib. Add a new `lib_<name>.go` file in
  `internal/apps/otelc-external-app`. In `init`, use `registerLibrary` to register the check.
  Make the library a direct requirement in that module (`GOWORK=off go mod tidy` in that
  directory). The External Application Build job fails if the rules module does not supply its
  contrib. Use one call that a rule matches and that needs no network: a constructor for a call rule
  (`gin.New()`, `options.Client()`), or one in-process use of the hooked type for a hook rule (an
  `httptest` request, `fasthttp.ServeConn` on a closed `net.Pipe`). Never import the contrib in the
  app, or the build passes either way. Skip it when:
  - the rules reach no contrib package;
  - building the library needs cgo or a system library, or it can't be linked into the same binary
    as a library the app already uses;
  - even constructing the library needs a server or the network.

`otelc-autostart` builds its app with `maintest`, which runs the first `otelc` on `PATH`, even
under `orchestrion go test`, and skips when there is none. Put the CLI at `OTELC_VERSION` first
on `PATH`, or the app is built with whatever older binary is there.

## Build enough context first

From the sources in `references.md`, learn:

- Orchestrion: the full set of join points and advice, and what advice templates can read (the `.`
  accessors).
- otelc: every rule kind, the `where` and `where.file` selectors, the target forms and `version`
  ranges, from `docs/rules.md`.

Orchestrion renders Go code templates into the matched AST node. otelc calls external hook functions
through a trampoline and `//go:linkname`, and can also inject raw code in-package (`inject_code`).
Prefer hooks; inject raw code only when it must run inside the target package. The exception is a
constructor whose result the instrumentation changes, such as a router that gets a middleware:
wrap its call sites with `wrap_call` instead (see "Rules" under "Design rules").

## Workflow

1. List every aspect in `contrib/<name>/orchestrion.yml` as (join point, advice, contrib function it
   calls).
2. Map each aspect with `pattern-mapping.md`, taking exact syntax from `references.md`.
3. Check the whole list against `feature-gaps.md`, not just the first aspect that trips a gap.
   Report every gap together instead of hacking around it. When a rule works around an otelc limit
   that has a cleaner fix upstream, put a `TODO` above it with the upstream issue link, and open
   the issue if none exists.
4. Author `contrib/<name>/otelc/` as **its own Go module**, holding the rules and the hooks. The
   hooks import `go.opentelemetry.io/otelc/pkg/hook`, which would otherwise land in the `go.mod` of
   everyone importing the contrib.
   - Module path MUST be `github.com/DataDog/dd-trace-go/contrib/<name>/otelc/v2`, version suffix
     last, like every other module in the repo.
   - The package needs at least one Go file, and that file must import the contrib. With no Go file,
     otelc stops with `package <path> is not part of a module`. Without the import, `go mod tidy`
     drops the requirement while `make fix-modules` keeps the replace directive, and otelc fails
     with "replaced but not required". A rules-only module blank-imports the contrib
     (`_ "github.com/DataDog/dd-trace-go/contrib/<name>/v2"`); a module with hooks already imports
     it.
   - Rule files live in this directory, named `otelc.yaml` or `*.otelc.yaml` (`.yml` works too).
     Each rule's `path:` is this package.
   - Comment a rule, or the first rule of a group of similar ones, only with what a reader would
     not expect: why it uses this rule kind and not a hook, a non-obvious exclusion, a known gap
     (`FIXME`, `TODO`). Keep it to a few lines, directly above the rule, never in a file header.
     Do not explain what otelc or the rule kind does, and do not mention Orchestrion.
   - Do not add the file-level `version:` key. It rejects pseudo-versions, and `OTELC_VERSION` is
     a `main` commit, so there is nothing valid to declare.
   - Not under `internal/`. otelc blank-imports the packages it reads rules from into the
     application's main package, so a rule-carrying package under `internal/` fails for every real
     user. `scripts/build_otelc_external_app.sh` guards this. A rule's `target:` may still be
     internal.
   - State the hooks and the contrib both need is exported from the **contrib package**. The hook
     module cannot reach `contrib/<name>/v2/internal/...`. Code that `inject_code` or `add_file`
     puts into the target package can import it.
   - Keep the hook layer thin. It is the only code that needs otelc to compile; everything else goes
     in normal sub-packages and stays unit-testable.
   - Require the published `go.opentelemetry.io/otelc/pkg` tag that the other hook modules use, not
     a pseudo-version (`OTELC_VERSION` is a commit on upstream `main`, `pkg` is tagged). Tidy the
     hook module and `otelc/all` after adding it, or the next build fails with "updates to go.mod
     needed".
5. Wire the module in:
   - Blank-import it from `otelc/all`, the way `orchestrion/all` lists integrations. otelc stops at
     nested modules, so `otelc/all` must name this module directly. Applications import
     `otelc/all`, so nothing else needs editing.
   - Add it to `go.work` (`make fix-modules` does not touch the workspace).
   - Run `make fix-modules`. It syncs local `replace` directives first (rewriting changed replace
     sets into one sorted `replace (...)` block), runs `go mod tidy` in dependency order so
     `otelc/all` tidies before `internal/apps/otelc-external-app` and
     `internal/orchestrion/_integration`, and re-syncs replace blocks afterward. Brand-new local
     requires receive `v2.0.0-00010101000000-000000000000` until release tagging.
   - If `contrib/<name>` has a `go.mod` and a non-empty `integration-suites.modules` entry, do not
     edit `.github/ci-components.yml`. CI derives the `otelc-integrations` path from
     `contrib/<name>/otelc/go.mod`, and the hook module inherits the parent's suite list. If the
     parent module has no suite list, add a non-empty list for the parent module (or an explicit
     hook module entry if the parent keeps a deliberate empty list). If the
     parent has no `go.mod`, add an explicit hook module entry, such as `contrib/os/otelc`. Add an
     explicit entry if the hook module needs a different suite list. For suites outside `contrib/`
     without a `*/otelc` entry, use `integration-suites.otelc-extra-suites`. Do not edit
     `.github/workflows/otelc.yml`. See [Wiring the module in](../../../contrib/OTELC.md#wiring-the-module-in).
6. Run the validation steps, plus the main app and dependency tests your rules need, and diff the
   otelc spans against the orchestrion ones.
7. From the repository root, in a shell **without** `GOWORK=off`:
   - `make fix-modules`, verifying a second run leaves `git diff` empty.
   - `make lint`, which covers only the root module and `internal/orchestrion/_integration`. Also
     run `golangci-lint run ./...` inside `contrib/<name>` and `contrib/<name>/otelc`.
   - `otelc cleanup`, then `make generate`, and commit what it changes (a new contrib dependency
     updates `internal/stacktrace/contribs_generated.go`). A stale `.otelc-build` in `_integration`,
     left by the validation runs, makes the generator fail with "expected exactly 1 package, got
     0", from `make generate` and from `go generate` alike.
8. Keep the PR description short. "Add otelc support for `<name>`" is usually the whole thing. Add a
   note only for an unmigrated aspect, a feature gap, an aspect reproduced by other means with the
   same observable behaviour, or tests added to pin down behaviour the migration relies on.
9. Check CI after opening the PR.
   - Read `Integration Test (ubuntu | stable)` in the `OTelc` workflow first. Matrix jobs nearly
     always fail for the same reason.
   - `failed to load instrumentation packages: ... go: updates to go.mod needed` means a module
     otelc reads has a stale `go.mod`, usually because CI builds a merge commit with a newer `main`.
     Merge `origin/main` and `go mod tidy` the module the error names.
   - Any other failure: fix and push if the cause is obvious, otherwise stop and agree on the fix.

## Design rules

These decide how the port is built. otelc limits with a workaround, and mistakes that fail late or
silently, are in `gotchas.md`. Read it before writing hooks or rules.

### Hooks

- Upstream limits hook imports to the target library, OpenTelemetry and the standard library, and
  expects hooks to honour `OTEL_GO_ENABLED_INSTRUMENTATIONS` / `OTEL_GO_DISABLED_INSTRUMENTATIONS`.
  Ours import the contrib and follow dd's own configuration instead; say so in the PR.
- A hooked constructor that calls another hooked constructor fires both. Hook only the inner
  funnel, or add a re-entrancy guard.
- Orchestrion weaves an aspect into dd-trace-go's own packages, contribs included, only when the
  aspect sets `tracer-internal: true`, so its call-site aspects skip the contrib's own calls. otelc
  has no such rule, and a definition-side hook fires for every caller. A hook on a library
  constructor fires again when the contrib's wrapper calls it, so a client built with the contrib
  is traced twice. A `wrap_call` rule with the contrib excluded from `target:` avoids this, as
  orchestrion's call-site aspects do. For a definition-side hook, prefer a runtime guard: the
  contrib marks a value the hook can read, such as the context
  (`contrib/gomodule/redigo/otelc/hook.go`). It skips only this hook and follows the context into
  new goroutines. When there is no such value, put `//otelc:ignore` above the contrib's call. It
  skips every hook on that goroutine for the whole statement, other integrations' too, and does
  not reach goroutines the call starts.
- A hook must not run application code. otelc recovers a panic in a hook and then runs the
  original call, so the code runs twice and the panic never reaches the caller. For routers and
  servers, see "Routers and servers" in `pattern-mapping.md`.
- Rules whose targets do the same thing and have the same signature can share one hook. Say in a
  comment above the rules why sharing is safe.
- Contrib code that only otelc builds need, such as a mark that stops a second span, goes in the
  contrib behind `instrumentation.OtelcEnabled()`, not in an `inject_code` rule that targets the
  contrib. A refactor of the contrib can make such a rule match nothing without any error, and
  the check costs plain builds only a bool test (`contrib/gorilla/mux/mux.go`,
  `contrib/redis/go-redis.v9/otelc_mark.go`).

### Rules

- When the instrumentation changes what a constructor returns, such as adding a middleware to a
  router or wrapping a client, wrap the constructor's call sites with `wrap_call` instead of
  hooking the constructor. The rewritten package imports the contrib, so Go initializes the
  contrib before a value built in a package-level variable, such as `var r = gin.New()`. A hook
  creates no import edge (see init ordering in `gotchas.md`), so it can build the contrib's
  middleware or client before the contrib's `init` runs, and the panic is swallowed. Queueing the
  calls does not help when the hook must change the value before the caller uses it. Explain this
  in a comment above the rule, since a hook looks like the more natural choice.
- A call-site rule that must also reach call sites in dependencies targets `**` and excludes the
  library and its contrib with `not:` entries (`contrib/go-chi/chi/otelc/otelc.yaml`).
- In `go f(x)` and `defer f(x)`, Go evaluates `x` at the statement and runs `f` later. A
  `wrap_call` template replaces `f(x)`, so pick its shape by how callers use the call:
  - When callers use the result, as with a constructor, pass the result to the wrapper:
    `echov4trace.Wrap({{ . }})` (`echo_v4_new` in `contrib/labstack/echo.v4/otelc/otelc.yaml`), or
    a closure that takes `{{ . }}` as its parameter. The original call then runs at the statement,
    which only matters in a `go` or `defer` statement, where the result is lost anyway.
  - When callers may run the call with `go` or `defer`, as with `fasthttp.ServeConn`, keep the
    call in the closure body and pass the call's arguments as the closure's parameters
    (`fasthttp_serve_conn_func` in `contrib/valyala/fasthttp/otelc/otelc.yaml`). Passing the
    result instead runs the whole call at the statement and blocks the caller of `go`.
  - Never move the call's arguments into a closure body. The body runs later, so they are no
    longer evaluated at the statement.
- To pass all of a call's arguments, use `{{ .CallArguments }}`, not `{{ .CallArgument 0 }},
  {{ .CallArgument 1 }}`. A caller may pass a single call that returns every argument
  (`sarama.NewSyncProducer(producerArgs())`), and `{{ .CallArgument 1 }}` then fails the build.
  Add a test case for that form.
- Rules of one integration must not use a field that another integration's rules add, as
  orchestrion's fiber aspect does with fasthttp's `DD_Instrumented`. The build then fails when
  only one of the two rule sets is loaded. Call a function the other integration's otelc module
  exports instead, which builds either way.

## Supporting docs

Do not copy rule syntax or API signatures into these docs; link the source in `references.md`.

- `pattern-mapping.md`: Orchestrion aspect patterns to the otelc rule that reproduces them, and
  how to hook a router or a server.
- `feature-gaps.md`: Orchestrion constructs otelc cannot reproduce (stop-and-flag cases).
- `gotchas.md`: otelc limits with a workaround, and mistakes that fail late or silently.
- `references.md`: sources of truth for Orchestrion and otelc.
