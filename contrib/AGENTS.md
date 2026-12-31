**BEFORE writing or editing ANY contrib code**, read the `apm-integrations` skill
([.agents/skills/apm-integrations/SKILL.md](../.agents/skills/apm-integrations/SKILL.md)). It holds
the authoring workflow and links into the guides, which hold the rules:

* [INTEGRATIONS.md](./INTEGRATIONS.md) -- authoring an integration.
* [ORCHESTRION.md](./ORCHESTRION.md) -- auto-instrumentation with Orchestrion.
* [OTELC.md](./OTELC.md) -- auto-instrumentation with otelc.
* [MANIFESTS.md](./MANIFESTS.md) -- writing and validating `manifest.yaml`.
* [README.md](./README.md) -- short reference: what integrations are and how to use one.

New integrations MUST support both Orchestrion and otelc auto-instrumentation, and MUST include
`internal/orchestrion/_integration` tests that pass under both.

When you add or change a `manifest.yaml`, you MUST fetch the public v1 JSON Schema and validate the file
against it, see [Validate a manifest](./MANIFESTS.md#validate-a-manifest).

## Updating Documentation

Keep this file short. Authoring rules go in [INTEGRATIONS.md](./INTEGRATIONS.md);
in [ORCHESTRION.md](./ORCHESTRION.md) and [OTELC.md](./OTELC.md) for auto-instrumentation; and in
[MANIFESTS.md](./MANIFESTS.md) for manifests. Update the skill when its workflow steps change, and
update the guides when a convention changes. When an `orchestrion.yml` uses a template variable or
join point that [ORCHESTRION.md](./ORCHESTRION.md) does not list, add it there. When an otelc rule
uses a pattern [OTELC.md](./OTELC.md) does not cover, add it there.
[README.md](./README.md) stays the short user-facing reference.

If these updates are not made, tell the developer to make changes or provide suggestions if requested.
