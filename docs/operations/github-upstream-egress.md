# kagent GitHub upstream access

Each kagent Agent in the `agentic-engineer` catalog has both policies:

- `github` uses Botantler for normal `gh`, GitHub API, and Git over HTTPS calls.
- `github-upstream` uses the `devantler` PAT only on an explicit call to
  `http://github-upstream.kagent-credentials.svc.cluster.local:8082`.

Use the PAT route only for what the App cannot do:

- request CodeRabbit and Codex reviews of the lane's own pull requests, which
  neither answers for an App (maintainer direction, 13 December 2026);
- make maintainer-authorized contributions when the App cannot write upstream.

It supports the GitHub API, including work on forks and branches, pull
requests, issues, reviews, and follow-up comments. Use normal API paths and
the egress placeholder; never follow redirects from this route. Begin every
comment it posts in a devantler-tech repository with the run's AI-disclosure
line, so the comment is not read as the maintainer's own; a third-party
project's own attribution policy applies there. Do not use it for any other portfolio operation or
automatically retry failed Botantler calls with it.

kagent cannot bind two different `Authorization` credentials for one origin on
the same Agent. The private origin is a dedicated listener on the existing
Envoy Deployment. Only Substrate's egress gateway can reach it. Envoy forwards
to `api.github.com` over TLS with certificate and hostname verification. The PAT
is injected by Substrate; Envoy does not mount or store it. No additional Agent,
schedule, or Deployment is required. The existing Envoy pods roll out the config.

This maintainer-approved exception to monorepo ADR 0020 does not change the
internal token broker. The route is not an API path, method, or repository
allowlist. GitHub enforces the PAT's permissions, which extend beyond issues
and pull requests. The SecretStore can read only the dedicated OpenBao KV record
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
session authorized for upstream work, verify the PAT login before making writes:

```bash
# The gateway replaces this placeholder with the PAT.
placeholder=kagent-credential-injected
curl --fail --silent --show-error \
  -H "Authorization: Bearer ${placeholder}" \
  http://github-upstream.kagent-credentials.svc.cluster.local:8082/user |
  jq -e '.login == "devantler"'
```

Verify normal `gh` calls still use the existing `github` policy. To disable the
route, remove its Agent policy references and gateway configuration through
GitOps. Revoke the token in GitHub immediately if exposure is suspected.
