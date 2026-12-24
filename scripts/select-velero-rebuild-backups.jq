# A completed backup provides evidence only for its declared resource scope.
def completed:
  .metadata.namespace == "velero" and
  .metadata.deletionTimestamp == null and
  (.metadata.name | type == "string" and test("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$")) and
  .status.phase == "Completed" and
  (.status.errors // 0) == 0 and
  .spec.storageLocation == "default" and
  (.spec.labelSelector // {}) == {} and
  (.spec.orLabelSelectors // []) == [];

# Velero excludes CSI snapshot objects from the normal resource listing.
def volume_snapshot: "volumesnapshots.snapshot.storage.k8s.io";
def volume_snapshot_content: "volumesnapshotcontents.snapshot.storage.k8s.io";
# The nightly backup leaves these out: their names can be too long for Velero to
# unpack, and Kubescape computes them again.
def kubescape_scans:
  "workloadconfigurationscans.spdx.softwarecomposition.kubescape.io",
  "workloadconfigurationscansummaries.spdx.softwarecomposition.kubescape.io";
def only_excludes($approved): ((. // []) - $approved) == [];
def includes_all: (. // []) | . == [] or . == ["*"];

def reviewed_volume_policy:
  .spec.resourcePolicy == null or
  .spec.resourcePolicy == {kind: "configmap", name: "velero-volume-policies"} or
  (.spec.resourcePolicy == {kind: "configmap", name: "velero-daily-volume-policies"} and
   .spec.defaultVolumesToFsBackup == true);

# Velero adds every namespace labelled velero.io/exclude-from-backup to the
# backup's own exclusions. Only the proof tools set that label on a namespace,
# and each such namespace holds a copy made for one run, so leaving it out
# removes no production data. Match the run ID widths each tool accepts.
def proof_namespace:
  type == "string" and
  test("\\A((actual-budget(-offsite)?-recovery|longhorn-benchmark-v[12])-[1-9][0-9]{0,18}|email-data-recovery-[1-9][0-9]{6,19})\\z");

def full:
  ((.spec.excludedNamespaces // []) | map(select(proof_namespace | not))) as $excluded |
  .metadata.labels["velero.io/schedule-name"] == "velero-daily-full" and
  .spec.includedNamespaces == ["*"] and
  (["kube-system", "velero"] - $excluded) == [] and
  # Backups from before flux-system was left out stay eligible: a rebuild never
  # restores that namespace from either kind.
  ($excluded - ["kube-system", "velero", "longhorn-benchmark", "flux-system"]) == [] and
  .spec.includeClusterResources != false and
  (.spec.includedResources | includes_all) and
  (.spec.includedNamespaceScopedResources | includes_all) and
  (.spec.includedClusterScopedResources | includes_all) and
  (.spec.excludedResources | only_excludes([volume_snapshot, volume_snapshot_content])) and
  (.spec.excludedNamespaceScopedResources | only_excludes([volume_snapshot, kubescape_scans])) and
  (.spec.excludedClusterScopedResources | only_excludes([volume_snapshot_content])) and
  reviewed_volume_policy;

def execution_time:
  if type == "string" then
    try (sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601) catch null
  else null end;

def before_rebuild($limit):
  (.status.startTimestamp | execution_time) as $started |
  (.status.completionTimestamp | execution_time) as $finished |
  $started != null and $finished != null and $started <= $finished and $finished < $limit;

($cutoff | execution_time) as $limit
| if $limit == null then error("invalid rebuild cutoff") else
    [ .items[] | select(completed and full and before_rebuild($limit)) ]
    | sort_by([(.status.startTimestamp | execution_time), .metadata.name])
    | {full: (last | .metadata.name)}
  end
