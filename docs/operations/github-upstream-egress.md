# kagent GitHub upstream access

Each kagent Agent in the `agentic-engineer` catalog has both policies:

- `github` uses Botantler for normal `gh`, GitHub API, and Git over HTTPS calls.
- `github-upstream` uses the `devantler` PAT only on an explicit call to
  `http://github-upstream.kagent-credentials.svc.cluster.local:8082`.

The PAT route exists for three things the App cannot do: request CodeRabbit and Codex
reviews, which neither answers for an App (maintainer direction, 13 December
2026; devantler-tech/monorepo#5418). Since 26 December 2026 that covers every open
devantler-tech pull request, whoever opened it. The second is to post a
[cross-lane review](#cross-lane-reviews) when no review provider answers
(maintainer decision, 20 December 2026), and the third to
contribute to the allow-listed upstream projects below (#7703). Envoy lets only
these calls through, and refuses everything else with `403`:

| Call | Why |
| --- | --- |
| `GET /user` | Check which login the route carries. |
| `POST /repos/devantler-tech/<repo>/issues/<number>/comments` | Post a review request on a devantler-tech issue or pull request. |
| `POST /repos/devantler-tech/<repo>/pulls/<number>/reviews` | Post a cross-lane review on a devantler-tech pull request. |
| `POST /repos/<upstream>/forks` | Fork an allow-listed upstream into devantler-tech. |
| `POST /repos/<upstream>/issues` | Open an upstream issue. |
| `POST /repos/<upstream>/pulls` | Open an upstream pull request from a devantler-tech branch. |
| `POST /repos/<upstream>/issues/<number>/comments` | Comment on an upstream issue or pull request. |
| `POST /repos/<upstream>/pulls/<number>/comments/<id>/replies` | Reply to a review comment on an upstream pull request. |

On a devantler-tech comment, the request body must be exactly `{"body": "<text>"}`.
Generate `<text>` with the
monorepo's `.claude/scripts/review-request-comment.sh`, using the current full
head SHA and no `--focus` suffix. The route checks the canonical disclosure,
the head marker and its matching standard trigger. It refuses free-form
comments and additional prose there. Upstream calls have their own body rules,
under [Upstream contributions](#upstream-contributions). Approvals, change
requests, every review that is not a cross-lane review,
merges, GraphQL, reads of repository content, edits and deletes are all refused,
so the route cannot approve or merge the lane's own work. Cursor Bugbot's bare
trigger is refused too, because it carries no disclosure line. Envoy resolves dot
segments and doubled slashes before matching, refuses an encoded slash, and drops
method-override headers.

Build the body with `jq`, which keeps `>` and the emoji as they are. Envoy also
accepts them written as the JSON escapes `\u003e` and `\ud83e\udd16`. Never follow
redirects from this route:

```bash
# The gateway replaces this placeholder with the PAT.
placeholder=kagent-credential-injected
jq -n --arg body "$comment" '{body: $body}' |
  curl --fail --silent --show-error \
    -H "Authorization: Bearer ${placeholder}" \
    -H 'Content-Type: application/json' --data-binary @- \
    "http://github-upstream.kagent-credentials.svc.cluster.local:8082/repos/devantler-tech/$repo/issues/$number/comments"
```

kagent cannot bind two different `Authorization` credentials for one origin on
the same Agent. The private origin is a dedicated listener on the existing
Envoy Deployment. Only Substrate's egress gateway can reach it. Envoy forwards
to `api.github.com` over TLS with certificate and hostname verification. The PAT
is injected by Substrate; Envoy does not mount or store it. No additional Agent,
schedule, or Deployment is required. The existing Envoy pods roll out the config.

This maintainer-approved exception to monorepo ADR 0020 does not change the
internal token broker. GitHub still enforces the PAT's own permissions; the
allowlist above is what keeps the route narrower than the PAT. The SecretStore
can read only the dedicated OpenBao KV record
at `secret/infrastructure/github/classic-personal-access-tokens/kagent-upstream`.
External Secrets syncs its `token` field for Substrate. The store, its
ServiceAccount and the ExternalSecret are in the apps layer
(`k8s/providers/hetzner/apps/agent-github-upstream/`), with the OpenBao role
and policy in `k8s/providers/hetzner/apps/openbao/`. The EgressPolicy stays in
the infrastructure layer: until the Secret exists it grants nothing, and
kagent keeps every Agent Ready. Do not put the token
value into a prompt, environment variable, shell argument, or run report.

After reconciliation, check ExternalSecret readiness and each Agent's
`EgressPoliciesApplied` condition without reading Secret data. From a kagent
session, verify the PAT login before posting:

```bash
placeholder=kagent-credential-injected
curl --fail --silent --show-error \
  -H "Authorization: Bearer ${placeholder}" \
  http://github-upstream.kagent-credentials.svc.cluster.local:8082/user |
  jq -e '.login == "devantler"'
```

Then check that a refused call stays refused, for example that
`POST /graphql` through the route answers `403`. Verify normal `gh` calls still
use the existing `github` policy. To disable the route, remove its Agent policy
references and gateway configuration through GitOps. Revoke the token in GitHub
immediately if exposure is suspected.

## Cross-lane reviews

A kagent draft is opened by an App, so CodeRabbit skips it and Cursor Bugbot
does not serve it. When Codex is also out of quota, no provider can review it.
One model lane may then review a draft that the other model lane wrote: Claude
reviews OpenAI's work, and OpenAI reviews Claude's. A lane never reviews its own
work. The OpenAI lane may also review a Dependabot or Renovate draft that the
Claude lane adapted. The monorepo's review-lanes guide holds the rules, including
how a run tells which lane wrote a pull request and when an adapted draft
qualifies.

Build the payload with the monorepo's `.claude/scripts/local-review-payload.sh`
and its `--cross-lane <author lane> <reviewer lane>` option, and post it as it
is to `POST /repos/devantler-tech/<repo>/pulls/<number>/reviews`. The route
lets a review through only when all of these hold:

- The payload starts with `commit_id`, a full 40-character commit, then
  `event`, set to `COMMENT`. It has one `event` key and one `commit_id` key.
  `APPROVE` and `REQUEST_CHANGES` are refused, so the review can raise findings
  but never approve or block.
- The body starts with a disclosure line, the cross-lane heading, a
  `Reviewed commit:` line with that same commit, and the two lane lines. Each
  lane is `claude` or `openai`, and the two differ.
- Every `body` in the payload, so every inline comment too, starts with a
  disclosure line.
- The top level holds only `commit_id`, `event`, `body` and `comments`, each
  at most once, so a second body or a differently spelled key is refused.
- The payload has no `\u` escape, and the call has no query string.

The route cannot see who wrote the pull request, so it checks the shape and not
the truth of the two lane lines. The run states them, as it states why each
provider was unavailable. The run that later judges the round with the
monorepo's `local-review-verdict.sh` reads the authoring lane from the pull
request's commits itself and passes it as `--author-lane`, and the round counts
only when the two agree. The reviewing lane stays the run's own statement,
because every lane posts as the same account. Dismissing, editing or deleting a review is refused.

The route also cannot see whether the target is a kagent draft, so a well-formed
review can reach any devantler-tech pull request the token covers. Such a review
is a disclosed comment that cannot approve or block. It never counts as a round,
because a pull request that no kagent lane wrote or adapted has no authoring lane
to pass as `--author-lane`.

## Upstream contributions

`<upstream>` is one of the repositories in the allowlist, which is one Envoy
route per repository in
`k8s/providers/hetzner/infrastructure/agents/model-proxy/config-map.yaml`:

- `kagent-dev/kagent`
- `kagent-dev/substrate`
- `coroot/coroot`

The maintainer decided on 14 December 2026 that forks live in devantler-tech
and that only reviewed repositories are reachable. Add a repository with a
reviewed pull request that copies an existing route and changes only the
repository name. In the same pull request, update
`scripts/tests/test-model-proxy-envoy-config.sh`: raise its count of proxied
routes by one and add the repository to the upstream contribution cases. The test
refuses any other change to a route's endpoints, and any route for devantler-tech
or the maintainer's own account in any letter case. A contribution still needs
the conditions in the monorepo's egress guide: its necessity recorded, the
employment boundary cleared and the target project's contribution and AI
policies met.

The flow keeps the PAT off every Git write:

1. Fork once into devantler-tech: `POST /repos/<upstream>/forks` with exactly
   `{"organization": "devantler-tech"}`, optionally with `"default_branch_only"`.
   GitHub Apps can fork only from accounts where they are installed, so Botantler
   cannot do this step. Any other body, such as a new fork name, is refused.
2. As Botantler, create the branch on `devantler-tech/<fork>` and add its commits
   with GraphQL `createCommitOnBranch`, like every other commit, so GitHub signs
   them. Never push commits with Git.
3. Open the issue or pull request through the route. A pull request's body must
   start with its `head` key, set to exactly one `devantler-tech:<branch>` as a
   plain string without escapes, so the checked `head` is the top-level one GitHub
   reads. With jq, write it as `{head: $h, base: $b, title: $t, body: $d}`. Any
   other `head` key, nested or not, is refused, as are
   `head_repo`, an `issue` number (GitHub would turn that existing issue into the
   pull request) and any `\u` escape in the body.
   Build bodies with `jq`, which writes ordinary text as it is, without `\u` escapes.
   The check also refuses a literal backslash followed by `u` quoted from code,
   which jq writes as `\\u`, so write such text another way, such as `U+0041`.
   A refused call changes nothing: the fork and branch stay, and the reworded body
   can be sent again.
   An issue's body may not set `labels`, `assignees`, `assignee`, `milestone`,
   `type` or `parent_issue_id`, which GitHub would otherwise apply as the maintainer
   when it creates the issue.

Every `POST` through the route goes without a query string. The checks read only
the JSON body, so a query string, which could carry the same fields, is refused.

The route checks that a pull request's head is a devantler-tech branch, not
which run made it. Only devantler-tech's own members and installed apps can write
to its forks, so every such branch is the portfolio's own work.

The route does not check attribution. Each upstream project's own policy on AI
assistance decides how a contribution is attributed, so that is the Agent's job,
not a property of this proxy.

Reviews, merges, edits, labels and every other call on an upstream repository are
refused, so the route can propose a change but never decide one.
