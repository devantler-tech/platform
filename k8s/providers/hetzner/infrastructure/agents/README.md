# Shared agent infrastructure

The [agentic-engineering plugin](https://github.com/devantler-tech/agent-plugins/tree/main/plugins/agentic-engineering/agents)
owns the definitions of Agentic Engineer and Agent Improver. The harness selects
a reviewed role from its pinned plugin. The manifests here bind those roles to
provider-specific sign-in, model configuration, permissions, workers, and state.
An app can use an existing agent by referencing its namespace and name.
The [schedule reconciler](schedules/) applies provider and role bindings to
the kagent schedule records and is shared by the API and subscription Jobs.

| Provider | Current production configuration |
| --- | --- |
| [Claude API](claude-api/) | Agentic Engineer on the active kagent credit schedule. |
| [Claude subscription](claude-subscription/) | Engineer and Improver share one subscription harness configuration. Their kagent schedules are paused pending production proof. |
| [Codex subscription](codex-subscription/) | Suspended ChatGPT sign-in and execution canary. The shared roles still need a production Codex binding. |

The [kagent](../../../../bases/infrastructure/controllers/kagent/) and
[Substrate](../../../../bases/infrastructure/controllers/substrate/) controllers
reconcile with their supporting infrastructure. The production apps inventory
applies the agents after that infrastructure is ready.
[Issue #7010](https://github.com/devantler-tech/platform/issues/7010) tracks the
Flux ownership transfer.
