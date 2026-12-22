.[0] as $before |
.[1] as $after |
[
  $before.ownership[] | select(.owner == "infrastructure-services") |
  . as $old |
  [$after.ownership[] | select(.id == $old.id)] |
  select(length == 1 and .[0].uid == $old.uid and .[0].pruneProtected == true and
    (.[0].owner == "apps" or .[0].owner == "infrastructure-operations")) |
  .[0]
] as $moved |
[$before, $after | [.ownership[] | select(.id == ["postgresql.cnpg.io","Cluster","umami","umami-db"]) | .uid]] as $databases |
select(length == 2 and
  $before.kubeSystemUID == $after.kubeSystemUID and
  ($databases[0] | length) == 1 and $databases[0] == $databases[1] and
  $before.artifactDigest != $after.artifactDigest and
  $before.sourceRevision != $after.sourceRevision and
  ($before.stages | index("infrastructure-services")) != null and
  ($after.stages | index("infrastructure-services")) == null and
  ($before.stages | length) > ($after.stages | length) and
  ($moved | length) == ([$before.ownership[] | select(.owner == "infrastructure-services")] | length) and
  any($moved[]; .owner == "apps" and .id == ["apps","StatefulSet","private-mail","private-mail"]) and
  any($moved[]; .owner == "apps" and .id == ["","PersistentVolumeClaim","private-mail","email-data-encrypted-1x"]) and
  any($moved[]; .owner == "infrastructure-operations" and .id == ["batch","CronJob","healthchecks","alert-publisher-heartbeat"])) |
{
  sourceRevision:$before.sourceRevision,
  candidateRevision:$after.sourceRevision,
  kubeSystemUID:$after.kubeSystemUID,
  stagesBefore:($before.stages | length),
  stagesAfter:($after.stages | length),
  objectsPreserved:($moved | length),
  candidateExternalHealthChecks:($after.excludedHealthChecks | length)
}
