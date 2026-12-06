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
its own model, runtime image, credentials, permissions, and storage. The
Claude subscription binding also supplies the common model, sign-in, and
egress for the canary, Engineer, and Improver.
The ModelConfig reference is part of an AgentTemplate, so each provider
renders its own template from the shared source.
[kagent base](kagent/) · [Claude base](claude/) · [Subscription binding](claude-subscription/binding/)

| Provider | Current production configuration |
| --- | --- |
| [Claude API](claude-api/) | Agentic Engineer on the active kagent credit schedule. |
| [Claude subscription](claude-subscription/) | Engineer and Improver share one subscription harness configuration. Their kagent schedules are paused pending production proof. |
| [Codex subscription](codex-subscription/) | Suspended ChatGPT sign-in and execution canary. The shared roles still need a production Codex binding. |
| [OpenAI API](openai-api/) | Model configuration only; no Agent uses it yet. It signs in through the shared model proxy. |

The [model proxy](model-proxy/) carries the API lanes' model calls without an API key. Its
refresher exchanges the proxy's own service-account token with OpenAI's workload identity
federation for an access token, which Envoy puts on each model call and each read of the model
list. No other endpoint of the project is reachable through it, though a model call can still name
the project's stored files or earlier responses by ID. The Claude API lane still has its own
Anthropic proxy in [claude-api](claude-api/) until it moves here.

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
