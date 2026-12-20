# Runner-group capability proof

The protected **Verify ARC Runner Group Capability** workflow verifies the
existing App and checks the KSail canary's runner group and job restrictions.
Runner activation and managed-analysis routing have their own acceptance gates.

Use protected main and the first attempt. The workflow proves production TLS and App
identity before checking the group. It binds its source and workflow revisions and
uses the existing production environment and deployment lock.

For adoption checks, an agent with Actions dispatch access can run the
read-only path through the existing protected workflow.

```sh
gh workflow run verify-arc-runner-group-capability.yaml --repo devantler-tech/platform \
  --ref main -f confirm=observe-arc-runner-group
```

The observation requests only runner-group and repository metadata read
permissions from the existing App. `OBSERVED_EXISTING` confirms the current group
matches the policy below. `HOLD_GROUP_ABSENT` means the complete inventory omitted the
group. Read the terminal verdict before proposing an Observe-only Crossplane import
or proceeding with separately authorized provisioning.

Use the exact confirmation `verify-arc-runner-group-capability` when a
write-capability proof is explicitly needed. Its disposable proof may create
and remove an invocation-owned group. Transport preflight examines declarations.

The existing identity verifier authenticates the App and installation before an
internal callback obtains a temporary installation token. The token remains in
memory and is restricted to the intended repository and permissions. Success
requires its revocation on exit. A usable token is revoked even when its returned
metadata is invalid; an uncertain mint or unusable successful response reports
`FAIL_CLEANUP` because revocation cannot be proved. Only fixed
`ARC_RUNNER_GROUP_CAPABILITY=<verdict>` lines are emitted.

`PASS_EXISTING` means the existing `platform` group has exactly the KSail
repository, public-repository access enabled, workflow restrictions enabled,
only the protected-main canary workflow allowed, and no self-hosted or hosted
runners. The verifier makes no changes to that group.

When that group is absent, the proof creates `ksail-capability-<run-id>` with the
same restrictions and zero runners. `PASS_DISPOSABLE` additionally requires
deleting the group created by that invocation and verifying its absence through
both the direct lookup and a complete group inventory. A pre-existing disposable
group is never adopted. Missing evidence, ambiguous ownership, changed identity,
new runner membership or failed cleanup prevents success.

`PASS_DISPOSABLE` proves API capability; it does not establish the configuration
of the actual ARC pool. Neither success verdict proves managed-analysis
eligibility. Its actual native workflow identity must be separately reviewed
before any workflow allow-list or routing change.

Pull requests run synthetic HTTPS/API fixtures without production credentials.
These fixtures establish command behavior, not production transport, account
capability, runner registration or a real analysis job.

```sh
go test -race ./scripts/verify-arc-app-identity
go vet ./scripts/verify-arc-app-identity
go run ./scripts/verify-arc-app-identity --preflight-runner-group
```

An ambiguous create response cannot establish ownership for automatic deletion.
Keep capability on hold while any reserved `ksail-capability-` group remains,
including residue from an earlier invocation. Verify it through the protected
operator path before another trial; do not adopt or delete another group's
resources to clear that hold.

Once a successful create identifies a new invocation-owned group, cleanup is
armed before checking its policy fields. Invalid create-response flags keep
capability on hold. Cleanup re-reads the live identity, default/inherited flags
and zero membership before deletion; unsafe live state reports `FAIL_CLEANUP`.

After cancellation, group removal, installation-token revocation and OpenBao
revocation share one six-second budget, including cleanup already in progress.
The authenticated tunnel remains available during that budget. Ordinary cleanup
retains each stage's existing timeout; any unconfirmed cleanup reports
`FAIL_CLEANUP` rather than capability success.
