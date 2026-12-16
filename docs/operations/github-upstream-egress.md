# kagent GitHub upstream access

Each kagent Agent in the `agentic-engineer` catalog has both policies:

- `github` uses Botantler for normal `gh`, GitHub API, and Git over HTTPS calls.
- `github-upstream` uses the `devantler` PAT only on an explicit call to
  `http://github-upstream.kagent-credentials.svc.cluster.local:8082`.

The PAT route exists for one thing the App cannot do: request CodeRabbit and Codex
reviews of the lane's own pull requests, which neither answers for an App
(maintainer direction, 13 December 2026; devantler-tech/monorepo#5418). Envoy
lets exactly two calls through, and refuses everything else with `403`:

| Call | Why |
| --- | --- |
| `GET /user` | Check which login the route carries. |
| `POST /repos/devantler-tech/<repo>/issues/<number>/comments` | Post a review request on a devantler-tech issue or pull request. |

The request body must be exactly `{"body": "<text>"}`. Generate `<text>` with the
monorepo's `.claude/scripts/review-request-comment.sh`, using the current full
head SHA and no `--focus` suffix. The route checks the canonical disclosure,
the head marker and its matching standard trigger. It refuses free-form
comments and additional prose. Reviews, approvals,
merges, GraphQL, reads of repository content, edits and deletes are all refused,
so the route cannot approve or merge the lane's own work. Cursor Bugbot's bare
trigger is refused too, because it carries no disclosure line. Upstream
contributions to third-party projects are not on the list; they need their own
reviewed allowlist before this route can carry them. Envoy resolves dot segments
and doubled slashes before matching, refuses an encoded slash, and drops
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
