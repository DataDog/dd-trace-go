# Project overview

## Read CONTRIBUTING.md First

**BEFORE reviewing, writing, or editing ANY code**, you MUST read [CONTRIBUTING.md](./CONTRIBUTING.md) and [README.md](./README.md).

Furthermore, be sure to follow [Effective Go guidelines](https://go.dev/doc/effective_go) when writing Go code.

Run required verification commands directly. If you pipe their output, enable `pipefail` so an earlier failure cannot be masked.

Before reviewing or changing files in these areas, read the applicable scoped instructions:

* [.github/AGENTS.md](./.github/AGENTS.md) -- for updating CI workflows, actions and scripts, in `.github/` and `.gitlab/`
* [contrib/AGENTS.md](./contrib/AGENTS.md) -- for updating contribs/integrations
* [ddtrace/tracer/AGENTS.md](./ddtrace/tracer/AGENTS.md) -- for updating core Datadog tracer implementations and features
* [internal/AGENTS.md](./internal/AGENTS.md) -- for updating features and implementations that are not customer facing
* [profiler/AGENTS.md](./profiler/AGENTS.md) -- for profiling updates

## Where documentation goes

Put docs and comments about one product or feature in the most specific place that fits:

1. The godoc of the option, config, or function that enables it.
2. The doc comment or `README.md` of the feature's own package.
3. The `AGENTS.md` of that package, for rules that only apply there.

Don't add product- or feature-specific content to shared files such as the root `README.md`, `CONTRIBUTING.md`, this file, or `ddtrace/tracer/doc.go`. These files grow with every feature, and they must stay short.

## Comments

Keep clear godoc comments on exported symbols and packages to guide users. Inside function bodies, let names, types, and control flow speak for themselves:

* Do not narrate what the code does line by line or restate symbol names.
* Add a body comment only for facts the code cannot express: non-obvious invariants, protocol or spec quirks, external constraints, concurrency contracts, or bug workarounds.
* Stay within `make lint/comments` limits (`func.body-lines=5`, `func.ratio=8` for functions with at least 10 code lines).
* Do not add `//nolint:maxcomments` to bypass the check unless a function genuinely requires extra lines for unavoidable invariants, and always state why.
