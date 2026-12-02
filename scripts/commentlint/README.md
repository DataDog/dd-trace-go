# commentlint

`commentlint` enforces function body comment budgets across all Go files in the
repository using [`github.com/samgozman/maxcomments-lint`](https://github.com/samgozman/maxcomments-lint).

## Rules

- `func.body-lines = 5`: at most 5 comment lines inside a function or closure body.
- `func.ratio = 8` with `ratio-min-lines = 10`: at most 1 body comment line per 8
  code lines for functions with at least 10 code lines.
- `func.doc-lines` and `file.*` stay disabled so public godoc and license headers
  are not capped.
- Generated files (`// Code generated ... DO NOT EDIT.`), `testdata/`,
  `tools/v2fix/_stage/` (analyzer test inputs), `example_test.go`, `vendor/`,
  and machine directives (`//go:...`, `//nolint:...`, `// +checklocks...`) are
  excluded.

## Usage

Run on the full repository:

```shell
make lint/comments
```

Run on specific directories or files:

```shell
(cd scripts/commentlint && GOWORK=off go run . -root ../.. ddtrace/tracer)
```

## Suppression

Prefer removing narration comments or moving concept documentation to package or
type godoc. Use `//nolint:maxcomments // <reason>` on a function signature or its
doc comment only when a function requires more lines to state non-obvious
invariants.
