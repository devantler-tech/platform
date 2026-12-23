def current_ready:
  .metadata.generation as $generation |
  ($generation | type == "number") and
  any(.status.conditions[]?;
    .type == "Ready" and .status == "True" and .observedGeneration == $generation);

def stage_contract:
  {name:.metadata.name, dependsOn:(.spec.dependsOn // []), wait:(.spec.wait // false),
    prune:.spec.prune, force:(.spec.force // false), deletionPolicy:(.spec.deletionPolicy // "MirrorPrune"),
    healthChecks:(.spec.healthChecks // []), healthCheckExprs:(.spec.healthCheckExprs // [])};

.items as $stages |
"stage-rehearsal-graph" as $root |
($source[0] | .spec.ref.digest == $digest and .spec.suspend != true and current_ready and
  ((.status.artifact.revision // "") | endswith($digest)) and
  .status.artifact.metadata["org.opencontainers.image.revision"] == ("stage@sha1:" + $revision)) and
($stages | map(.metadata.name) | sort) == (($projection[0].stages + [$root]) | sort) and
([$stages[] | select(.metadata.name != $root) | stage_contract] | sort_by(.name))
  == ($projection[0].dependencyContract | sort_by(.name)) and
all($stages[];
  .spec.path == (if .metadata.name == $root then "./" else "./" + .metadata.name end) and
  .spec.sourceRef.kind == "OCIRepository" and .spec.sourceRef.name == "stage-rehearsal-source" and
  (.spec.sourceRef.namespace | IN(null, "", "flux-system")) and .spec.suspend != true and
  ((.status.lastAppliedRevision // "") | endswith($digest)) and current_ready)
