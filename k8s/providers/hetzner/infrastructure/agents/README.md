# Shared agent infrastructure

The [agentic-engineering plugin](https://github.com/devantler-tech/agent-plugins/tree/main/plugins/agentic-engineering/agents)
owns the definitions of Agentic Engineer and Agent Improver. The harness selects
a reviewed role from its pinned plugin. The manifests here bind those roles to
provider-specific sign-in, model configuration, permissions, workers, and state.
An app can use an existing agent by referencing its namespace and name.
The [schedule reconciler](../../apps/agent-schedules/) applies provider and role bindings to
the kagent schedule records and is shared by the API and subscription Jobs.

The [kagent template base](../../../../bases/infrastructure/agents/kagent/)
supplies the AgentTemplate skeleton. The
[Claude runtime base](../../../../bases/infrastructure/agents/claude/) adds
the native Claude Harness and plugin mount for both Claude lanes. An
AgentTemplate selects one ModelConfig, so provider bindings render their own
templates from the shared source. Use the provider's name for its ModelConfig.
Engineer and Improver share the [Claude subscription template and harness](claude-subscription/).
Each Agent grants access to its own state store. Substrate keeps the sessions
distinct and the harness selects the reviewed role from the compiled agent identity.

The [GitHub policy source](../../../../bases/infrastructure/agents/github-egress/)
defines the API and Git HTTPS grants. Each provider binds its own credential.
The Claude API lane adds upload and download destinations, and both Claude
subscription roles use the same read-only GitHub policy. The
[role store base](../../../../bases/infrastructure/agents/role-store/) shares
the store, credential generator, and policy definitions with each role's own
volume, origin, and credential.

| Provider | Current production configuration |
| --- | --- |
| [Claude API](claude-api/) | Agentic Engineer on the active kagent credit schedule. |
| [Claude subscription](claude-subscription/) | Engineer and Improver share a subscription template and harness. Each role has a dedicated state store. |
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
