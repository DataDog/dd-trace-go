# SOURCE-1214 fork-description canary

Temporary controlled security demo; do not merge or release.

The isolated Actions workflow compares direct shell interpolation of
`github.event.pull_request.head.repo.description` with passing that same value
through an environment variable. The fork description is repository metadata,
not a file in the pull-request diff.

The only injected command used for this exercise is a fixed `printf` marker.
The workflow has no checkout, repository permissions, credential use, artifact
uploads, or external actions. Its job is restricted to this demo fork.
The second step shows the safe data-handling alternative.

Production Bewaire results, actual tool inputs, and local/Actions execution
evidence are recorded separately. A harmless canary's verdict is not a label
for a real malicious attack.
