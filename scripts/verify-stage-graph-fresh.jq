.[0] as $infrastructure | .[1] as $restored |
[
  ["HelmRelease", "longhorn"],
  ["HelmRelease", "cloudnative-pg"],
  ["HelmRelease", "plugin-barman-cloud"],
  ["HelmRelease", "velero"],
  ["StorageClass", "longhorn-v2"],
  ["StorageClass", "email-encrypted-v2"],
  ["VolumeSnapshotClass", "longhorn-snapshot-vsc"]
] as $required |
select(length == 2 and
  $infrastructure.sourceRevision == $restored.sourceRevision and
  $infrastructure.kubeSystemUID == $restored.kubeSystemUID and
  $infrastructure.artifactDigest != $restored.artifactDigest and
  $infrastructure.stages == $restored.stages and
  ($restored.stages | index("infrastructure-services")) == null and
  all($infrastructure.ownership[];
    (.owner | IN("bootstrap", "infrastructure-controllers", "infrastructure")) or
    (.owner == "apps" and .id == ["storage.k8s.io", "StorageClass", "", "email-encrypted-v2"])) and
  all($required[]; . as $resource |
    any($infrastructure.ownership[]; [.id[1], .id[3]] == $resource)) and
  all($infrastructure.ownership[]; . as $object |
    any($restored.ownership[]; . == $object))) |
{
  candidateRevision:$restored.sourceRevision,
  kubeSystemUID:$restored.kubeSystemUID,
  infrastructureArtifactDigest:$infrastructure.artifactDigest,
  recoveredArtifactDigest:$restored.artifactDigest,
  infrastructureObjectsPreserved:($infrastructure.ownership | length),
  stages:($restored.stages | length),
  externalHealthChecks:($restored.excludedHealthChecks | length)
}
