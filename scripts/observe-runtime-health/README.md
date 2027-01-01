# Read-only runtime health observation

These workflows use confirmation `observe-runtime-health` on `main`. The shared
`prod-operation.yaml` workflow verifies the dispatch, restores ephemeral
credentials after building the observer, and encrypts its output. The observer
validates the dispatch environment and selects the check from the runner's
workflow ref.

## Runtime health

Dispatch `observe-runtime-health.yaml` for the general snapshot. It reads the
fixed Coroot service and the project named `platform`, then the Kubescape rule
and binding APIs. It prints aggregate facts only: no
workload names, messages, risk details, addresses or credentials. Invalid or
incomplete responses and transport errors produce `UNVERIFIED` and exit 2.
The application inventory must be nonempty; an empty or absent response cannot
become a clean snapshot. The dedicated alerts query propagates database errors
that the overview's context otherwise hides.

Application issues, log-error **patterns**, and risks refer to a fixed one-hour
window. Absolute request timestamps use Coroot's epoch-millisecond convention.
Window edges match its whole-second resolution, including in the reported snapshot.
Log-pattern counts are application-audit findings, not a complete raw-log
event count. Alert counts are current observations; the firing total retains
the greater of the dedicated query and the per-severity overview peaks during
collection. The unresolved total includes the dedicated query's complete count,
independently of its one-entry detail limit. Dismissed risks remain in the total,
and unknown statuses are reported separately.

Rule counts cover the Kubescape namespace; binding counts cover cluster-scoped
bindings. References resolve by ID, exact name or tags, in the released
node-agent's precedence order. The chart's mismatched `Port forward` name does
not resolve to the `Port forward to pod` definition. Ambiguous names are unknown.
The rule readback proves object presence and references only. It
does not trigger a detector or prove delivery, namespace coverage or complete
runtime security. `full_platform_acceptance_verified` deliberately remains false:
this diagnostic is one evidence source, never a platform all-clear.

## Nightly backup

For the production deployment rule, dispatch `verify-nightly-backup.yaml` from
`main` after the backup window with confirmation `observe-runtime-health`. Wait
for that fresh **Verify Nightly Backup Read Only** run to succeed. This workflow
reads only the nightly schedule and its backups. It succeeds only when
`nightly_backup_status` is `COMPLETED` for the latest scheduled slot. `MISSING`,
`INCOMPLETE` and `UNKNOWN` fail the run.
The detailed verdict remains in the encrypted output.

## Velero restore sizing

Dispatch `verify-velero-restore-envelope.yaml` from `main` for the size comparison.
It uses the final written-object count from the newest completed, unexpired scheduled
backup and compares it with the 50,000-object restore rehearsal. The protected operation
reports exit code `0` within the tested object count, `3` above it, and `2` when
the backup or count cannot be verified. The backup record and its actual count
are omitted from the output. Use the verdict to inform sizing with headroom.
The rehearsal measured synthetic volumes, so the verdict covers object count alone.
[Restore rehearsal](https://github.com/devantler-tech/platform/pull/8733)

Run `go test ./scripts/observe-runtime-health` without cluster credentials for
response, failure, target-discovery and dispatch-boundary controls.
