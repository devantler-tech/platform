# Shared agent infrastructure

The [agentic-engineering plugin](https://github.com/devantler-tech/agent-plugins/tree/main/plugins/agentic-engineering/agents)
owns the definitions of Agentic Engineer and Agent Improver. The harness selects
a reviewed role from its pinned plugin. The manifests here bind those roles to
provider-specific sign-in, model configuration, permissions, workers, and state.
An app can use an existing agent by referencing its namespace and name.
The [schedule reconciler](../services/agent-schedules/) applies provider and role bindings to
kagent schedule records. The infrastructure services stage runs this Job after
the agent catalog is deployed.

The kagent base supplies the Agent and AgentTemplate skeletons. The Claude
base adds the Harness runtime type. Each provider sets
its own model, runtime image, credentials, permissions, and snapshot storage.
The shared agent context is a template's system prompt: who the agents are,
how they reach what they may use, and the rules every run keeps. Every
provider's template reads it. The ModelConfig reference is part of an AgentTemplate, so each provider
has one template, which both roles' Agents use. A run restores its memory from a
[store](role-stores/) and saves it after. While it runs, no other run can use that store. The
Engineer has one store for its Claude providers, one for its OpenAI providers and one for each
further Engineer on a subscription, so all five can work at the same time. They don't
see each other's notes, and the claim on GitHub keeps them off the same issue. The Improver has one
store for all its providers. The Claude subscription and Codex harnesses also leave each
run's record there, under `runs/<UTC date>/`, once the run has saved and
released its memory: the run's transcript and its subagents' transcripts, gzipped
(`transcript-<HHMMSS>.jsonl.gz`, `transcript-<HHMMSS>/agent-<id>.jsonl.gz`), and a
short report (`report-<HHMMSS>.md`). Records are kept for 60 days and to 768 MiB
a store, oldest days first; a run without room, or one that was stopped, saves
its report alone. About every ten minutes a run under way also saves a copy of its
memory beside the role's own and a report that says `unfinished`. When a run is
cut off, the next one goes on from that copy
([checkpoint](../../../../../scripts/kagent-harness/cmd/lane-state/checkpoint.go)).
Every run also leaves one short row that is never removed
(`runs/rows/<UTC date>-<HHMMSS>.json`): its agent, harness, models, reasoning
levels, start, duration, outcome and tokens, and no text it wrote
([row](../../../../../scripts/kagent-harness/cmd/lane-state/row.go)). Sign-in tokens, key-shaped strings and the lines of the role's
private findings are taken out of every record, as written; the same facts put
in other words are not
([lane-state](../../../../../scripts/kagent-harness/cmd/lane-state/record.go)). A
read-only reader in each store serves `runs/` and nothing else, through the
Kubernetes service proxy, to the maintainer and the lane's read-only cluster
view ([run-reader](role-stores/role-run-reader.yaml)). The GitHub egress, the
read-only cluster view, the credentials namespace and the workers' identity live
in the [shared agent infrastructure](shared/).
[kagent base](../../../../bases/infrastructure/agents/kagent/) ·
[Claude base](../../../../bases/infrastructure/agents/claude/) ·
[Agent context](../../../../bases/infrastructure/agents/context/)

| Provider | Current production configuration |
| --- | --- |
| [Claude API](claude-api/) | Agentic Engineer and Agent Improver on kagent's native harness, sharing one template and one harness. It signs in through the shared model proxy. The Engineer runs once a day and the Improver once a week. While the Anthropic workspace's credit is used up, each run is refused and ends at once. |
| [Claude subscription](claude-subscription/) | Agentic Engineer and Agent Improver on their kagent schedules, sharing one template and one harness. |
| [OpenAI API](openai-api/) | Agentic Engineer and Agent Improver on their kagent schedules, sharing one template and one Codex harness. It signs in through the shared model proxy. |
| [OpenAI subscription](openai-subscription/) | Agentic Engineer and Agent Improver on their kagent schedules, sharing one template and the OpenAI API's Codex harness. A run holds the ChatGPT plan's one sign-in for the whole run. |

The providers' scheduled runs share one [pool of gVisor workers](worker-pool.yaml). A worker
holds no credential: the gateway adds each Agent's own at egress.

The [model proxy](model-proxy/) carries the API lanes' model calls without an API key: OpenAI's on
port 8080 and Anthropic's on 8081. A refresher for each provider exchanges the proxy's own
service-account token with that provider's workload identity federation for an access token,
which Envoy puts on the provider's model calls. On the OpenAI port it also reads the model list;
no other endpoint of the project is reachable, though a model call can still name the project's
stored files or earlier responses by ID. The Anthropic port reaches only the Messages API.

The [page reader](page-reader/) reads public web pages for the roles once they are allowed to use it:
[how it works](../../../../../docs/operations/page-reader.md).

The [kagent](../../../../bases/infrastructure/controllers/kagent/) and
[Substrate](../../../../bases/infrastructure/controllers/substrate/) CRD
installers run in `infrastructure-controllers`. Their runtime releases,
databases, credentials, and this catalog reconcile in `infrastructure`.
The `apps` stage uses the existing agent names when it reconciles the
portfolio schedules.

## Plugin delivery

The four templates mount the same signed, digest-pinned OCI plugin. The Claude
subscription template uses `opt/agent-plugins/agentic-engineering`. Its harness
receives the template's OCI reference as `LANE_PLUGIN_OCI` and verifies that
kagent mounts the whole Claude-format plugin once. The other templates select
their skills from `opt/agent-plugins/agentic-engineering-native` in the same
package.
[Kagent plugin guide](https://kagent.dev/docs/kagent/latest/skills-and-mcp/plugins/)

The deployed plugin revision has separate Claude and Codex manifests. Kagent
loads `.claude-plugin/plugin.json` as a whole plugin on Claude. Its native
Codex adapter uses an API-key-backed provider and requires the Agent Plugins
format for selected skills. An OpenAI subscription run replaces that provider
with OpenAI's own, signed in with the plan; no run has proved the complete role yet.
[Kagent harness guide](https://kagent.dev/docs/kagent/latest/agents/agent-harness/)
