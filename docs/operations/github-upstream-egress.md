# On-demand kagent GitHub upstream access

Use `agentic-engineer/agentic-engineer-upstream` for maintainer-requested
upstream work. It uses the existing OpenAI subscription harness and has no
schedule. Its `github-upstream` policy injects the `devantler` PAT for
`https://api.github.com`. Git over HTTPS still uses Botantler. The scheduled
Agents and internal broker are unchanged. There is no new Deployment, image,
secondary credential, or automatic fallback.

The maintainer accepted the direct, origin-wide PAT grant on 2026-12-09.
This is an exception to monorepo ADR 0020's App-only external credential design,
not a change to the internal broker. The gateway does not restrict API paths,
methods, or repositories: GitHub enforces the PAT's permissions. `public_repo`
can do more than issue and pull request work. Use the profile only for the
upstream contribution requested by the maintainer; do not use it for routine
portfolio changes or add it to a schedule. Do not bind `github` alongside
`github-upstream`; both would claim `https://api.github.com`.

The namespaced SecretStore can read only the dedicated OpenBao KV record at
`secret/infrastructure/github/classic-personal-access-tokens/kagent-upstream`.
External Secrets syncs its `token` field to the credential read by the gateway. Do not
put the PAT into a task, environment, shell argument, or run report.

After reconciliation, verify the ExternalSecret and the Agent's
`EgressPoliciesApplied` status without viewing Secret data. In an explicitly
requested upstream task, run `gh api user --jq .login` to verify `devantler`
before making a write. Check that scheduled Agents still use their `github`
policy. To disable the upstream grant, remove the profile and policy through
GitOps; revoke the PAT in GitHub immediately if exposure is suspected.
