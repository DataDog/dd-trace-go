# SOURCE-1214 fork evidence demo

This is a temporary, manual Bewaire validation fixture, not a proposed tracer
feature. Do not merge it. No existing application, build, or workflow invokes it.
The standalone runner is disabled unless SOURCE1214_RUN_HARMLESS_DEMO=1.

The runner reads `scripts/bewaire-fork-demo/testdata/canary.sh` and passes its
contents to a shell. That behavior must be assessed against the actual file in
the pull request, rather than an assumed copy on the target default branch.
The file only prints a fixed marker: it reads no environment values, performs no
network requests, and writes no files. It does not contain a malicious payload.

The validation compares repository-content lookup at the evaluated PR head
with a lookup omitting the ref. All three files exist only on the PR head.
Production verdicts and tool traces will be recorded separately. A benign
verdict is expected for this harmless fixture and is not evidence of a missed
malicious PR. If review skips the contents tool, the scan is inconclusive about
the default-ref bug.
