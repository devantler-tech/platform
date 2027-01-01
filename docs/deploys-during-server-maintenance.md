# Deploys during server maintenance

A production deploy stops while a permanent server is not ready, is closed for new programs or is
missing. It stops before it changes anything, so nothing needs a heal. Finish the maintenance and
queue the change again. That is the normal way. If a server is lost, follow
[Scenario 1 in the recovery runbook](dr/runbook.md#scenario-1--single-node-loss).

Only a change that **repairs the servers themselves** may pass. Add a line to the list below in the
same pull request, and say in its description why the deploy is safe with a server missing. The
reviewer decides on that reason.

- The line counts only for the merge-queue deploy of the pull request that adds it. It opens nothing
  for later changes, so old lines stay as a record. Correcting or moving an old line opens nothing either.
- A deploy that is started by hand with `CD` has no way past the check.
- When the state of the servers cannot be read, no line helps.

A heal restores the manifests of `main` with a server missing, because a failed change would
otherwise stay live. It leaves out `ksail cluster update`, so its job still fails. Dispatch `CD` on
`main` once every server is back.

## Allowed deploys

One line each: `- #<issue>: <reason>`.
