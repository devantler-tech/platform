# Recover a degraded CloudNativePG replica

The database health alert points to the failed `cnpg-degraded-alert` Job. Read
its logs with read-only cluster access. The replica finding records the
namespace and name of the affected Cluster and its ready and desired
instance counts. Keep that evidence in the incident record with the same
access as the logs.

## Identify what is holding up recovery

1. Read the Cluster status and its instance Pods. Confirm the current and
   target primary, the expected instance count and which member is unready.
   If a primary is missing or the Cluster is still switching primaries, follow
   the applicable [disaster recovery procedure](runbook.md).
2. Read recent events and the unready member's PostgreSQL logs. A waiting Pod
   may need its server, storage or scheduling problem resolved before it can
   start. For a running former primary, establish whether it still requests a
   WAL segment that has been removed and whether an archive can supply it.
3. If a reviewed workflow covers the case, use its observation first. Compare
   its diagnosis with the Cluster and member named in the alert. Stop on an
   incomplete observation or a different target.

## Select the reviewed recovery

- **Release Stuck Database Member** covers the waiting member and missing
  primary case and the supported former primary that needs to be rebuilt
  after losing required WAL. Follow the workflow's observe-first steps in
  [the single-node recovery procedure](runbook.md#scenario-1--single-node-loss).
- **Replace Failed Wedding Standby** covers the specific failed standby
  documented in its [recovery procedure](../../scripts/replace-wedding-standby/README.md).
  That procedure distinguishes the initial repair from the completed-join
  continuation and records the separate approvals they require.
- For any other Cluster or condition, prepare a reviewed repair for that
  exact member. Keep its volumes and the serving members in place while the
  recovery is being assessed.

After an approved repair, check that the Cluster has its expected number of
ready instances and that the application answers through its normal user
path. Check the next alert run for recovery. After a cancelled or uncertain
repair, collect a fresh read-only observation before taking another action.
