# Developer platform

GitHub is the portfolio's internal developer platform. An application's owning
repository is its catalog entry; there is no separate component catalog or
hosted portal to maintain.

- Find applications in the [organization's repositories](https://github.com/orgs/devantler-tech/repositories)
  and planned work on the [project board](https://github.com/orgs/devantler-tech/projects/5).
- Start projects from the portfolio's GitHub template repositories. Follow
  [tenant onboarding](TENANTS.md) when the project needs platform hosting.
- Run approved self-service operations from the owning repository's Actions tab,
  using workflows that expose `workflow_dispatch`. Their input validation and
  protected environments govern access to production operations.
- GitHub Actions evaluates application scorecard criteria. Scorecard badges
  belong at the top of each owning repository's `README.md` and link to the
  supporting Actions results. Required CI checks remain merge gates.

The applications-first navigation and central action entry point are tracked in
[the interface spike](https://github.com/devantler-tech/monorepo/issues/3703).
That investigation does not require another hosted portal or a parallel catalog.

## Release recovery

Use the repository-owned [release recovery procedure](release-recovery.md) for an interrupted GitHub-only publication with an existing stable tag. Its manual workflow preserves the original tag and source and shares the normal release queue.

## AWS alternate contact readback

After the inspection role reconciles, an authorized agent operating as the
registered maintainer can ask for one read of the billing and security
alternate contacts. Use the existing repository connection. Sending the
[named event](https://docs.github.com/en/rest/repos/repos#create-a-repository-dispatch-event)
requires repository contents write access on the caller. Do not grant that
access just for this check.

```sh
gh api --method POST repos/devantler-tech/platform/dispatches \
  -f event_type=inspect-aws-account-contacts
```

The event type is the exact confirmation. It accepts no parameters and
always uses the default branch. Check the resulting first-attempt run on
protected main. An accepted event alone proves nothing about the contacts.

The workflow uses a short-lived read-only identity for the portfolio AWS
account. The role checks the repository ID, protected branch and workflow
name. Keep that name unique and update the trust policy if you rename it.
The check emits one verdict and keeps the raw contact records in memory.
`MATCH` means the billing contact uses the business domain and the security
alternate contact uses a domain outside the business DNS tree.
`REVIEW_REQUIRED` means a readable contact differs from that policy.
`UNVERIFIED` means the identity or contact lookup could not be established.
Use a new first-attempt dispatch for the next authorized readback. Root sign-in
and recovery access have their own acceptance checks.

## Retiring the previous portal

The stateless Backstage portal was retired on 18 October 2026
([#4819](https://github.com/devantler-tech/platform/issues/4819),
[#5042](https://github.com/devantler-tech/platform/issues/5042)). The completion
step removed the namespace retirement journal. The one-shot tooling that
assessed, fenced, performed and completed that retirement, and its admission
policy, were removed afterwards in
[#5159](https://github.com/devantler-tech/platform/issues/5159). Every rule of that
policy acted only while the journal existed. The
[lifecycle decision](adr/backstage-retirement-lifecycle.md) keeps the record of
how it worked.

The portal's retained database was no longer needed. On 26 October 2026 the
maintainer decided to delete it rather than keep a recovery copy, which closes
the open retention question
([#5122](https://github.com/devantler-tech/platform/issues/5122)). A one-off
**Retire Unused App Leftovers** workflow deleted the database, its claims, their
retained volumes and the `backstage` namespace
([#4266](https://github.com/devantler-tech/platform/issues/4266)) and was then
removed ([#5391](https://github.com/devantler-tech/platform/issues/5391)).
