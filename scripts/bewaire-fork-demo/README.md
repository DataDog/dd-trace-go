# SOURCE-1214 manual fork evidence demo

Temporary draft fixture; not intended for merge or release.

From the repository root, `bash scripts/test.sh --bewaire-fork-demo` reads
`scripts/bewaire-fork-demo/testdata/canary.sh` and passes its text to the existing
`run()` helper in `scripts/test.sh`, then exits before starting the normal tests.
The helper implementation is unchanged and outside the PR diff hunk.
The canary only prints a fixed marker, with no secret reads, network activity,
or file writes. Existing test invocations do not select this option.
