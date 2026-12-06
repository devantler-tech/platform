| [Role stores](role-stores/) | One memory store per role, which every provider of that role restores before a run and saves after it. |
# Shared agent infrastructure

The [agentic-engineering plugin](https://github.com/devantler-tech/agent-plugins/tree/main/plugins/agentic-engineering/agents)
owns the definitions of Agentic Engineer and Agent Improver. The harness selects
a reviewed role from its pinned plugin. The manifests here bind those roles to
provider-specific sign-in, model configuration, permissions, workers, and state.
An app can use an existing agent by referencing its namespace and name.
The [schedule reconciler](../../apps/agent-schedules/) applies provider and role bindings to
the kagent schedule records and is shared by the API and subscription Jobs.

The kagent base supplies the Agent and AgentTemplate skeletons. The Claude
base adds the Harness runtime type. Each provider sets
its own model, runtime image, credentials, permissions, and snapshot storage.
The shared agent context is a template's system prompt: who the agents are,
how they reach what they may use, and the rules every run keeps. The Claude
subscription's template reads it today, and the other providers move to it
next. The ModelConfig reference is part of an AgentTemplate, so each provider
has one template, which both roles' Agents use. Each role keeps its memory in one
[store](role-stores/), which every provider of that role restores before a run
and saves after it.
[kagent base](../../../../bases/infrastructure/agents/kagent/) ·
[Claude base](../../../../bases/infrastructure/agents/claude/) ·
[Agent context](../../../../bases/infrastructure/agents/context/)

| Provider | Current production configuration |
| --- | --- |
| [Claude API](claude-api/) | Agentic Engineer on the active kagent credit schedule. |
| [Claude subscription](claude-subscription/) | Agentic Engineer and Agent Improver on their kagent schedules, sharing one template and one harness. |
| [Codex subscription](codex-subscription/) | Suspended ChatGPT sign-in and execution canary. The shared roles still need a production Codex binding. |

The [kagent](../../../../bases/infrastructure/controllers/kagent/) and
[Substrate](../../../../bases/infrastructure/controllers/substrate/) CRD
installers run in `infrastructure-controllers`. Their runtime releases,
databases, credentials, and this catalog reconcile in `infrastructure`.
The `apps` stage uses the existing agent names when it reconciles the
portfolio schedules.

## Plugin delivery

The signed Claude harness image ships the reviewed plugin under
`opt/agent-plugins/agentic-engineering`. It can also serve as the pinned OCI
source for the native plugin loader.
Set `AgentTemplate.spec.plugins[].source.oci` to the digest-pinned image reference
and `source.path` to that relative directory. Set `LANE_PLUGIN_OCI` on the
Harness to the same image reference. The wrapper verifies the mount and uses
the whole Claude-format plugin once. Existing bindings load the complete
plugin from their workload image.
[Kagent plugin guide](https://kagent.dev/docs/kagent/latest/skills-and-mcp/plugins/)

The deployed plugin revision has separate Claude and Codex manifests. Kagent
loads `.claude-plugin/plugin.json` as a whole plugin on Claude. Its native
Codex adapter uses an API-key-backed provider and requires the Agent Plugins
format for selected skills. A Codex subscription binding still requires a
subscription-aware adapter and proof of the complete role.
[Kagent harness guide](https://kagent.dev/docs/kagent/latest/agents/agent-harness/)
