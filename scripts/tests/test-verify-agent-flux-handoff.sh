#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
REAL_KUBECTL="$(command -v kubectl)"
REAL_SLEEP="$(command -v sleep)"
export REAL_KUBECTL REAL_SLEEP
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
mkdir "${work}/bin"
cat >"${work}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
uid=12345678-1234-1234-1234-123456789abc
pv="pvc-${uid}"
revision="latest@${PLATFORM_MANIFEST_DIGEST}"
pruning='{kustomize.toolkit.fluxcd.io/prune: disabled}'
case "${1}" in
  kustomize)
    if [[ "${2}" == */tenants ]]; then
      if [[ "${ADOPTION_CASE}" == handoff-no-rendered-protection ]]; then pruning='{}'; fi
      printf 'apiVersion: v1\nkind: ConfigMap\nmetadata: {namespace: example, name: handoff-example, annotations: %s}\n' "${pruning}"
      if [[ "${ADOPTION_CASE}" == handoff-tenant-binding-* ]]; then
        printf '%s\n' '---' 'apiVersion: vault.m.upbound.io/v1beta1' 'kind: ProviderConfig' \
          "metadata: {namespace: openbao, name: infrastructure-tenants, annotations: ${pruning}}"
      fi
      if [[ "${ADOPTION_CASE}" == handoff-tenant-added* ||
        ("${ADOPTION_PHASE}" == before-publish && "${ADOPTION_RACE}" == parallel-*) ]]; then
        printf '%s\n' '---' 'apiVersion: v1' 'kind: Namespace' "metadata: {name: new-tenant, annotations: ${pruning}}"
      fi
    elif [[ "${2}" == */testkube/runtime ]]; then
      printf 'apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {namespace: testkube, name: testkube, annotations: %s}\n' "${pruning}"
    elif [[ "${2}" == */provider-credentials ]]; then
      printf 'apiVersion: v1\nkind: ServiceAccount\nmetadata: {namespace: openbao, name: crossplane-token-minter, annotations: %s}\n' "${pruning}"
    elif [[ "${2}" == */agents ]]; then
      printf 'apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata: {namespace: codex-engineer, name: sign-in-v2, annotations: %s}\n' "${pruning}"
      case "${ADOPTION_CASE}" in
        *store*) printf '%s\n' '---' 'apiVersion: v1' 'kind: Service' "metadata: {namespace: agentic-engineer, name: role-store, annotations: ${pruning}}" ;;
        *protection*) printf '%s\n' '---' 'apiVersion: api.kagent.dev/v1alpha3' 'kind: Harness' 'metadata: {namespace: agentic-engineer, name: claude}' ;;
      esac
    else
      cohort="${2##*/}"
      printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata: {name: %s.example.org, annotations: %s}\n' "${cohort}" "${pruning}"
    fi
    ;;
  --context)
    case "${*}" in
      *' wait '*)
        [[ "${ADOPTION_PHASE}" == after-reconcile ]]
        ;;
      *' go-template='*'metadata.uid'*)
        # Arguments: --context admin@prod --request-timeout=10s get <type> <name> ...
        if [[ "${5}" =~ \.v[0-9] ]]; then
          # The cluster does not serve the rendered API version yet.
          if [[ "${ADOPTION_RACE}" == version-unserved ]]; then
            printf 'error: the server does not have a resource type\n' >&2
            exit 1
          fi
        elif [[ "${5}" == *.* ]]; then
          printf '%s\n' "${5}" >>"${STUB_READS}/reads-without-version"
        fi
        case "${*}" in
          *' handoff-example '*)
            stage=apps
            if [[ "${ADOPTION_PHASE}" == after-reconcile ]]; then
              stage=infrastructure-tenants
            fi
            if [[ "${ADOPTION_RACE}" == parallel-* ]]; then
              for ((attempt = 0; attempt < 100; attempt++)); do
                [[ ! -e "${STUB_READS}/provider-started" ]] || break
                "${REAL_SLEEP}" 0.05
              done
              if [[ ! -e "${STUB_READS}/provider-started" ]]; then
                printf 'The second named read did not start alongside the first\n' >&2
                exit 1
              fi
              if [[ "${ADOPTION_RACE}" == parallel-first-read-fails ]]; then
                printf 'Forced first named read failure\n' >&2
                exit 1
              fi
            fi
            printf 'handoff-uid|flux-system|%s|disabled\n' "${stage}"
            ;;
          *' crossplane-token-minter '*)
            stage=infrastructure-tenants
            if [[ "${ADOPTION_PHASE}" == after-reconcile ]]; then stage=infrastructure; fi
            printf 'token-minter-uid|flux-system|%s|disabled\n' "${stage}"
            ;;
          *' get helmrelease.v2.helm.toolkit.fluxcd.io testkube '* | *' get helmrelease.helm.toolkit.fluxcd.io testkube '*)
            stage=apps
            testkube_uid=testkube-uid
            protection=disabled
            if [[ "${ADOPTION_PHASE}" == after-reconcile || "${ADOPTION_CASE}" == handoff-testkube-settled ]]; then
              stage=infrastructure-services
            fi
            case "${ADOPTION_CASE}" in
              handoff-testkube-unprotected) protection='<no value>' ;;
              handoff-testkube-unexpected-owner) stage=infrastructure-tenants ;;
              handoff-testkube-replaced) testkube_uid=replacement-uid ;;
              handoff-testkube-rollback*)
                if [[ "${ADOPTION_PHASE}" == before-publish ]]; then stage=infrastructure-operations; fi
                if [[ "${ADOPTION_CASE}" == handoff-testkube-rollback-unprotected ]]; then protection='<no value>'; fi
                if [[ "${ADOPTION_CASE}" == handoff-testkube-rollback-replaced ]]; then testkube_uid=replacement-uid; fi
                ;;
            esac
            printf '%s|flux-system|%s|%s\n' "${testkube_uid}" "${stage}" "${protection}"
            ;;
          *' get providerconfig.v1beta1.vault.m.upbound.io infrastructure-tenants '*)
            if [[ "${ADOPTION_RACE}" == parallel-* ]]; then
              if [[ "${ADOPTION_PHASE}" == before-publish && -e "${STUB_READS}/provider-started" ]]; then
                if [[ ! -e "${STUB_READS}/provider-inventory-checked" ]]; then
                  printf 'Re-read the absent ProviderConfig before checking its inventory\n' >&2
                  exit 1
                fi
                : >"${STUB_READS}/provider-reread"
              fi
              : >"${STUB_READS}/provider-started"
              if [[ "${ADOPTION_RACE}" == parallel-first-read-fails ]]; then
                "${REAL_SLEEP}" 0.25
              fi
              : >"${STUB_READS}/provider-finished"
            fi
            if [[ "${ADOPTION_PHASE}" == before-publish ]]; then
              [[ "${*}" == *' --ignore-not-found '* ]]
            else
              printf 'tenant-provider-uid|flux-system|infrastructure-tenants|disabled\n'
            fi
            ;;
          *' get namespace new-tenant '*)
            if [[ "${ADOPTION_PHASE}" == before-publish ]]; then
              [[ "${*}" == *' --ignore-not-found '* ]]
              if [[ "${ADOPTION_RACE}" == parallel-* && ! -e "${STUB_READS}/provider-reread" ]]; then
                printf 'Read a third object before finishing the first pair\n' >&2
                exit 1
              fi
            else
              printf 'new-tenant-uid|flux-system|infrastructure-tenants|disabled\n'
            fi
            ;;
          *' sign-in-v2 '*)
            if [[ "${ADOPTION_PHASE}" == before-publish || "${ADOPTION_CASE}" == no-final-owner ]]; then
              printf '%s|<no value>|<no value>|disabled\n' "${uid}"
            else
              if [[ "${ADOPTION_CASE}" == new-uid ]]; then uid=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee; fi
              printf '%s|flux-system|infrastructure|disabled\n' "${uid}"
            fi
            ;;
          *' role-store '*)
            if [[ "${ADOPTION_CASE}" == forbidden-store ]]; then
              printf '%s\n' 'Error from server (Forbidden)' >&2
              exit 1
            fi
            # A layer creates the object between the guard's first and second read.
            if [[ "${ADOPTION_RACE}" == appeared && -e "${STUB_READS}/role-store" ]]; then
              printf 'store-uid|flux-system|apps|<no value>\n'
              exit 0
            fi
            : >"${STUB_READS}/role-store"
            if [[ "${ADOPTION_PHASE}" == before-publish || "${ADOPTION_CASE}" == absent-after-store ]]; then
              if [[ "${*}" != *' --ignore-not-found '* ]]; then
                printf '%s\n' 'Error from server (NotFound): services "role-store" not found' >&2
                exit 1
              fi
            else
              printf 'store-uid|flux-system|infrastructure|disabled\n'
            fi
            ;;
          *' claude '*)
            # Apps applies the object between the guard's first and second read.
            moved=false
            if [[ "${ADOPTION_RACE}" == owner-moved && -e "${STUB_READS}/claude" ]]; then moved=true; fi
            : >"${STUB_READS}/claude"
            if [[ "${ADOPTION_PHASE}" == after-reconcile || "${ADOPTION_CASE}" == already-released-protection ||
              "${ADOPTION_CASE}" == apps-*-existing-protection || "${ADOPTION_CASE}" == blocked-*-protection ||
              "${ADOPTION_CASE}" == controllers-progressing-existing-protection ]]; then
              harness_uid=harness-uid
              if [[ "${ADOPTION_CASE}" == replaced-protection ]]; then harness_uid=changed-uid; fi
              jq -n --arg uid "${harness_uid}" --arg test "${ADOPTION_CASE}" --argjson moved "${moved}" '
                {apiVersion:"api.kagent.dev/v1alpha3", kind:"Harness",
                 metadata:{name:"claude", uid:$uid, labels:{"kustomize.toolkit.fluxcd.io/namespace":"flux-system",
                                                            "kustomize.toolkit.fluxcd.io/name":
                                                              (if $moved then "apps" else "infrastructure" end)}}} |
                if $test=="unowned-protection" then del(.metadata.labels)
                elif ($test|endswith("still-protected-protection")) then
                  .metadata.annotations={"kustomize.toolkit.fluxcd.io/prune":"disabled"}
                else . end' |
                "${REAL_KUBECTL}" patch --local --type=merge -p '{}' -f - -o "${@: -1}"
            else
              printf 'harness-uid|flux-system|infrastructure|disabled\n'
            fi
            ;;
          *'.example.org '*)
            printf 'crd-uid|flux-system|infrastructure-controllers|disabled\n'
            ;;
          *) exit 2 ;;
        esac
        ;;
      *' get ocirepositories.source.toolkit.fluxcd.io '*)
        signature=True
        signature_generation=1
        if [[ "${ADOPTION_CASE}" == unverified-store ]]; then signature=False; fi
        if [[ "${ADOPTION_CASE}" == apps-stale-source-existing-protection ]]; then signature_generation=0; fi
        jq -n --arg revision "${revision}" --arg signature "${signature}" --arg test "${ADOPTION_CASE}" \
          --argjson signature_generation "${signature_generation}" '
          {metadata:{generation:1}, spec:{url:"oci://ghcr.io/devantler-tech/platform/manifests",
            verify:{provider:(if $test=="blocked-unverified-protection" or
              $test=="blocked-infrastructure-unverified-protection" or $test=="blocked-infrastructure-health-unverified-protection" then "generic" else "cosign" end)}},
            status:{observedGeneration:1, artifact:{revision:$revision},
            conditions:[{type:"SourceVerified",status:$signature,observedGeneration:$signature_generation},
                        {type:"Ready",status:"True",observedGeneration:1}]}}'
        ;;
      *' get kustomization/infrastructure-operations '*)
        [[ "${ADOPTION_CASE}" == handoff-testkube-rollback* ]]
        # An older revision without the entry, the restored revision before its
        # prune, then the finished handback. Only the last one is proof.
        printf 'read\n' >>"${STUB_READS}/operations-inventory"
        jq -cn --argjson read "$(wc -l <"${STUB_READS}/operations-inventory")" --arg revision "${revision}" '
          {metadata:{name:"infrastructure-operations"},
           status:{
             lastAttemptedRevision:(if $read == 1 then "latest@sha256:older" else $revision end),
             inventory:{entries:(if $read == 2 then [{id:"testkube_testkube_helm.toolkit.fluxcd.io_HelmRelease"}] else [] end)}}}'
        ;;
      *' get kustomizations.kustomize.toolkit.fluxcd.io '*)
        if [[ "${ADOPTION_CASE}" == handoff-* ]]; then
          if [[ "${ADOPTION_PHASE}" == before-publish && "${ADOPTION_RACE}" == parallel-* ]]; then
            [[ -e "${STUB_READS}/provider-finished" ]] || exit 1
            : >"${STUB_READS}/provider-inventory-checked"
          fi
          jq -n --arg revision "${revision}" --arg test "${ADOPTION_CASE}" '
            "apps" as $previous |
            ($test|startswith("handoff-testkube-")) as $testkube |
            (if $testkube then "infrastructure-services" else "infrastructure-tenants" end) as $stage |
            {items: ([$previous, $stage, "infrastructure", "infrastructure-controllers", "infrastructure-operations"] |
              map(. as $name | {
              metadata:{name:$name, namespace:"flux-system", generation:2},
              status:{observedGeneration:2,
                lastAppliedRevision:(if ($test=="handoff-stale" or $test=="handoff-testkube-stale") and
                  $name==$previous then "stale" else $revision end),
                conditions:[{type:"Ready", status:"True", observedGeneration:2}],
                inventory:{entries:[
                  {id:"baseline"},
                  (if $testkube and ($name==$stage or ($name==$previous and $test=="handoff-testkube-duplicate") or
                      ($name=="infrastructure-operations" and $test=="handoff-testkube-rollback-duplicate"))
                   then {id:"testkube_testkube_helm.toolkit.fluxcd.io_HelmRelease"} else empty end),
                  (if ($testkube|not) and (($name==$stage and $test!="handoff-missing") or
                      ($name==$previous and $test=="handoff-duplicate") or
                      ($name=="infrastructure" and $test=="handoff-third-owner"))
                   then {id:"example_handoff-example__ConfigMap"} else empty end),
                  (if $name=="infrastructure"
                   then {id:"openbao_crossplane-token-minter__ServiceAccount"} else empty end),
                  (if $name=="infrastructure-tenants" and ($test|startswith("handoff-tenant-binding-"))
                    and ($test=="handoff-tenant-binding-inventoried" or env.ADOPTION_PHASE=="after-reconcile")
                   then {id:"openbao_infrastructure-tenants_vault.m.upbound.io_ProviderConfig"} else empty end),
                  (if $name=="infrastructure-tenants" and ($test|startswith("handoff-tenant-added"))
                    and ($test=="handoff-tenant-added-inventoried" or env.ADOPTION_PHASE=="after-reconcile")
                   then {id:"_new-tenant__Namespace"} else empty end)]}}}))}'
          exit 0
        fi
        controllers_progressing=false
        if [[ "${ADOPTION_CASE}" == controllers-progressing-existing-protection ]]; then
          if [[ "${ADOPTION_RACE}" != inventory-settles || ! -e "${STUB_READS}/inventory" ]]; then
            controllers_progressing=true
          fi
          : >"${STUB_READS}/inventory"
        fi
        jq -n --arg revision "${revision}" --arg test "${ADOPTION_CASE}" \
          --argjson controllers_progressing "${controllers_progressing}" '
          {items: (["infrastructure-controllers", "infrastructure", "apps"] | map(
            . as $stage |
            ($stage=="apps" and ($test|startswith("apps-"))) as $unready |
            (if $test=="apps-stale-existing-protection" then "stale" else $revision end) as $attempt |
            (if $test=="apps-apply-failed-existing-protection" then "ReconciliationFailed"
             else "HealthCheckFailed" end) as $reason |
            (if ($unready and $test=="apps-unobserved-existing-protection") or
              ($stage=="infrastructure" and $test=="apps-stale-infrastructure-existing-protection")
             then 1 else 2 end) as $observed |
            {metadata:{name:$stage,namespace:"flux-system",generation:2},
              spec:{sourceRef:{kind:"OCIRepository",name:"flux-system"}}, status:{observedGeneration:
                (if $unready and $test=="apps-new-generation-existing-protection" then 1 else $observed end),
              lastAppliedRevision:
                (if $unready or ($test=="stale-store" and $stage=="apps") then "stale" else $revision end),
              lastAttemptedRevision:$attempt,
              conditions:(if $unready then [
                {type:"Ready",status:"False",reason:$reason,observedGeneration:$observed},
                {type:"Healthy",status:"False",reason:$reason,observedGeneration:$observed}
              ] else [{type:"Ready",status:"True",observedGeneration:$observed}] end), inventory:{entries:[
                {id:"baseline"},
                (if $test=="missing-store" and $stage=="infrastructure" then
                  {id:"agentic-engineer_role-store__Service"}
                elif ($test=="previous-owner-protection" or $test=="apps-duplicate-existing-protection" or
                  $test=="blocked-duplicate-protection" or $test=="blocked-infrastructure-duplicate-protection" or $test=="blocked-infrastructure-health-duplicate-protection") and $stage=="apps" then
                  {id:"agentic-engineer_claude_api.kagent.dev_Harness"}
                elif ($test|endswith("protection")) and $stage=="infrastructure" then
                  {id:"agentic-engineer_claude_api.kagent.dev_Harness"}
                else empty end)]}}} |
            if $controllers_progressing and $stage == "infrastructure-controllers" then
              .status.conditions=[
                {type:"Ready",status:"Unknown",reason:"Progressing",observedGeneration:2},
                {type:"Reconciling",status:"True",reason:"Progressing",observedGeneration:2}]
            elif ($test|startswith("blocked-infrastructure-health-")) then
              # Infrastructure applied this revision, then failed or is retrying its health check;
              # apps waits for it at the revision both last applied (7 December 2026).
              "latest@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" as $prior |
              (if $test=="blocked-infrastructure-health-other-revision-protection"
                then "latest@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
                else $revision end) as $checked |
              "Running health checks for revision \($checked) with a timeout of 30m0s" as $running |
              if $stage=="infrastructure-controllers" then
                if $test=="blocked-infrastructure-health-stale-controller-protection" then
                  .status.lastAppliedRevision=$prior
                else . end
              elif $stage=="infrastructure" then
                .spec.dependsOn=(if $test=="blocked-infrastructure-health-no-dependency-protection"
                  then [] else [{name:"infrastructure-controllers"}] end) |
                .status.lastAppliedRevision=(if $test=="blocked-infrastructure-health-other-prior-protection"
                  then "latest@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd" else $prior end) |
                .status.lastAttemptedRevision=(if $test=="blocked-infrastructure-health-unattempted-protection"
                  then $prior else $revision end) |
                .status.conditions=(
                  if ($test|startswith("blocked-infrastructure-health-failed-")) then [
                    {type:"Ready",status:"False",reason:"HealthCheckFailed",observedGeneration:2,
                      message:"health check failed after 30m0s: timeout waiting for: [Agent/example/example status: InProgress]"},
                    {type:"Healthy",status:"False",reason:"HealthCheckFailed",observedGeneration:2,
                      message:"health check failed after 30m0s"}]
                  else [
                    {type:"Reconciling",status:"True",reason:"Progressing",observedGeneration:2,message:$running},
                    {type:"Ready",status:"Unknown",reason:"Progressing",observedGeneration:2,
                      message:"Reconciliation in progress"},
                    (if $test=="blocked-infrastructure-health-applying-protection" then
                      {type:"Healthy",status:"False",reason:"HealthCheckFailed",observedGeneration:2,
                        message:"timeout waiting for: [Agent/example/example status: InProgress]"}
                    else
                      {type:"Healthy",status:"Unknown",reason:"Progressing",message:$running,
                        observedGeneration:(if $test=="blocked-infrastructure-health-stale-protection" then 1 else 2 end)}
                    end)] end)
              else
                .spec.dependsOn=[{name:(if $test=="blocked-infrastructure-health-wrong-dependency-protection"
                  then "infrastructure-controllers" else "infrastructure" end)}] |
                .status.lastAppliedRevision=$prior |
                .status.observedGeneration=(if $test=="blocked-infrastructure-health-apps-new-generation-protection"
                  then 1 else .status.observedGeneration end) |
                .status.lastAttemptedRevision=(if $test=="blocked-infrastructure-health-apps-attempted-protection"
                  then $revision
                  elif $test=="blocked-infrastructure-health-mixed-prior-protection"
                  then "latest@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
                  else $prior end) |
                .status.conditions=(if $test=="blocked-infrastructure-health-apps-ready-protection" then
                  [{type:"Ready",status:"True",observedGeneration:2,reason:"ReconciliationSucceeded",
                    message:"Applied revision: \($prior)"}]
                  else [{type:"Ready",status:"False",observedGeneration:2,
                    reason:(if $test=="blocked-infrastructure-health-apps-other-reason-protection"
                      then "ReconciliationFailed" else "DependencyNotReady" end),
                    message:"dependency '"'"'flux-system/infrastructure'"'"' is not ready"}] end)
              end
            elif ($test|startswith("blocked-infrastructure-")) then
              "latest@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" as $prior |
              if $stage=="infrastructure-controllers" then
                if $test=="blocked-infrastructure-stale-controller-protection" then
                  .status.lastAppliedRevision=$prior
                else . end
              elif $stage=="infrastructure" then
                .spec.dependsOn=(if $test=="blocked-infrastructure-no-dependency-protection" then []
                  else [{name:"infrastructure-controllers"}] end) |
                .status.lastAppliedRevision=$prior |
                .status.lastAttemptedRevision=(if $test=="blocked-infrastructure-build-other-revision-protection"
                  then "latest@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
                  else .status.lastAttemptedRevision end) |
                # A build failure (7 December 2026): Flux could not substitute a variable, so this
                # attempt applied nothing; in this fixture the inventory describes the prior revision.
                .status.conditions=(if ($test|startswith("blocked-infrastructure-build-")) then
                  [{type:"Ready",status:"False",
                    observedGeneration:(if $test=="blocked-infrastructure-build-stale-protection" then 1 else 2 end),
                    reason:"BuildFailed",
                    message:"post build failed for Deployment.v1.apps/example: envsubst error: variable not set (strict mode)"}]
                  else [{type:"Ready",status:"False",observedGeneration:2,
                    reason:(if $test=="blocked-infrastructure-artifact-protection" then "ArtifactFailed" else "ReconciliationFailed" end),
                    message:(if $test=="blocked-infrastructure-not-dry-run-protection" or
                      $test=="blocked-infrastructure-artifact-protection"
                      then "server-side apply did not complete" else "Deployment/test/example dry-run failed: admission denied" end)}]
                  end)
              else
                .spec.dependsOn=[{name:(if $test=="blocked-infrastructure-wrong-dependency-protection"
                  then "infrastructure-controllers" else "infrastructure" end)}] |
                .status.lastAppliedRevision=(if $test=="blocked-infrastructure-mixed-prior-protection"
                  then "latest@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
                  else $prior end) |
                .status.lastAttemptedRevision=.status.lastAppliedRevision |
                .status.conditions=[{type:"Ready",status:"False",observedGeneration:2,
                  reason:"DependencyNotReady",message:"dependency flux-system/infrastructure is not ready"}]
              end
            elif ($test|startswith("blocked-")) then
              "latest@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" as $prior |
              .status.lastAppliedRevision=(if $test=="blocked-mixed-protection" and $stage=="infrastructure"
                then $revision else $prior end) |
              .status.lastAttemptedRevision=(if $stage!="infrastructure-controllers" then $prior
                elif $test=="blocked-controller-build-other-revision-protection"
                then "latest@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
                else $revision end) |
              .status.observedGeneration=1 |
              .status.conditions=[{type:"Ready",status:"False",
                observedGeneration:(if ($test=="blocked-stale-protection" and $stage=="apps") or
                  ($test=="blocked-controller-build-stale-protection" and $stage=="infrastructure-controllers")
                  then 1 else 2 end),
                reason:(if $stage!="infrastructure-controllers" then "DependencyNotReady"
                  elif ($test|startswith("blocked-controller-build-")) then "BuildFailed"
                  else "ReconciliationFailed" end),
                message:(if $stage=="infrastructure-controllers" and ($test|startswith("blocked-controller-build-"))
                  then "post build failed for CronJob.v1.batch/example: envsubst error: variable not set (strict mode)"
                  elif $stage=="infrastructure-controllers" and $test!="blocked-non-dry-run-protection"
                  then "CronJob/test/example dry-run failed: admission denied" else "dependency is not ready" end)}] |
              if $stage=="infrastructure-controllers" and ($test|startswith("blocked-controller-checking-")) then
                (if $test=="blocked-controller-checking-other-revision-protection" then $prior else $revision end) as $checked |
                "Running health checks for revision \($checked) with a timeout of 25m0s" as $running |
                .status.observedGeneration=2 |
                .status.conditions=[
                  {type:"Ready",status:"Unknown",reason:"Progressing",observedGeneration:2,
                    message:"Reconciliation in progress"},
                  (if $test=="blocked-controller-checking-applying-protection" then
                    {type:"Healthy",status:"False",reason:"HealthCheckFailed",observedGeneration:2,
                      message:"timeout waiting for: [HelmRelease/velero/velero status: InProgress]"}
                  else
                    {type:"Healthy",status:"Unknown",reason:"Progressing",message:$running,
                      observedGeneration:(if $test=="blocked-controller-checking-stale-protection" then 1 else 2 end)}
                  end)]
              elif $stage=="infrastructure-controllers" and ($test|startswith("blocked-controller-health-")) then
                .status.observedGeneration=2 |
                .status.conditions[0].reason="HealthCheckFailed" |
                .status.conditions[0].message="health check failed after apply" |
                if $test=="blocked-controller-health-no-healthy-protection" then . else
                  .status.conditions += [{type:"Healthy",status:"False",reason:"HealthCheckFailed",
                    observedGeneration:(if $test=="blocked-controller-health-stale-protection" then 1 else 2 end)}]
                end
              else . end
            elif $stage=="apps" and ($test|startswith("apps-health-checking-")) then
              # A retry at the same revision: Flux applied and recorded the inventory and now runs
              # its health checks. While the retry is still applying, Healthy keeps the last failure.
              (if $test=="apps-health-checking-other-revision-existing-protection"
                then "latest@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
                else $revision end) as $checked |
              "Running health checks for revision \($checked) with a timeout of 30m0s" as $running |
              .status.conditions=[
                {type:"Reconciling",status:"True",reason:"ProgressingWithRetry",observedGeneration:2,message:$running},
                {type:"Ready",status:"Unknown",reason:"Progressing",observedGeneration:2,
                  message:"Reconciliation in progress"},
                (if $test=="apps-health-checking-applying-existing-protection" then
                  {type:"Healthy",status:"False",reason:"HealthCheckFailed",observedGeneration:2,
                    message:"timeout waiting for: [User/example/example status: InProgress]"}
                else
                  {type:"Healthy",status:"Unknown",reason:"Progressing",message:$running,
                    observedGeneration:(if $test=="apps-health-checking-stale-existing-protection" then 1 else 2 end)}
                end)]
            else . end))} |
          if ($test | startswith("blocked-infrastructure-health-tenant-")) then
            (.items[] | select(.metadata.name=="apps")) as $apps |
            ($apps | .metadata.name="infrastructure-tenants" |
              .status.inventory.entries=(if $test=="blocked-infrastructure-health-tenant-duplicate-protection"
                then [{id:"agentic-engineer_claude_api.kagent.dev_Harness"}] else [] end) |
              if $test=="blocked-infrastructure-health-tenant-new-protection" then
                .status |= del(.lastAppliedRevision, .lastAttemptedRevision, .observedGeneration)
              elif $test=="blocked-infrastructure-health-tenant-wrong-source-protection" then
                .spec.sourceRef.name="unexpected"
              elif $test=="blocked-infrastructure-health-tenant-other-reason-protection" then
                .status.conditions[0].reason="HealthCheckFailed"
              elif $test=="blocked-infrastructure-health-tenant-stale-condition-protection" then
                .status.conditions[0].observedGeneration=1
              elif ($test | startswith("blocked-infrastructure-health-tenant-failed-")) then
                .status.lastAttemptedRevision=$revision |
                .status.conditions=[
                  {type:"Ready",status:"False",reason:"HealthCheckFailed",observedGeneration:2},
                  {type:"Healthy",status:"False",reason:"HealthCheckFailed",observedGeneration:2}] |
                if $test=="blocked-infrastructure-health-tenant-failed-unrelated-protection" then
                  .spec.dependsOn=[{name:"infrastructure-controllers"}]
                else . end
              else . end) as $tenants |
            (if ($test | startswith("blocked-infrastructure-health-tenant-stalwart-"))
              then "infrastructure-stalwart" else "infrastructure-tenants" end) as $appsDep |
            (.items[] | select(.metadata.name=="apps")) |=
              (.spec.dependsOn=[{name:$appsDep}] |
                .status.conditions[0].message="dependency flux-system/\($appsDep) is not ready" |
                if $test=="blocked-infrastructure-health-tenant-new-protection" then
                  .status.observedGeneration=1
                else . end) |
            if ($test | startswith("blocked-infrastructure-health-tenant-failed-")) then
              (.items[] | select(.metadata.name=="infrastructure")).status |=
                (.lastAppliedRevision=$revision |
                 .conditions=[{type:"Ready", status:"True", observedGeneration:2}])
            else . end |
            if $test=="blocked-infrastructure-health-tenant-missing-protection" then . else .items += [$tenants] end |
            if $appsDep=="infrastructure-stalwart" then
              .items += [($tenants | .metadata.name=$appsDep | .spec.dependsOn=[{name:"infrastructure-tenants"}] |
                .status.conditions[0].message=(if $test=="blocked-infrastructure-health-tenant-stalwart-wrong-blocker-protection"
                  then "dependency flux-system/infrastructure is not ready"
                  else "dependency flux-system/infrastructure-tenants is not ready" end))]
            else . end
          else . end'
        ;;
      *' get configmap longhorn-v2-codex-sign-in '*)
        [[ "${ADOPTION_CASE}" != no-journal ]]
        phase=copy-verified-detached
        if [[ "${ADOPTION_CASE}" == unfinished ]]; then phase=copying; fi
        jq -n --arg phase "${phase}" --arg uid "${uid}" --arg pv "${pv}" '
          "111:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" as $owner |
          {metadata:{annotations:{"storage.platform.devantler.tech/sign-in-copy-owner":$owner}},
           data:{record:({Run:"111", Source:"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Phase:$phase,
             Target:{UID:$uid, Namespace:"codex-engineer", Name:"sign-in-v2"},
             PV:{UID:"bbbbbbbb-1111-2222-3333-cccccccccccc", Name:$pv},
             Volume:{UID:"cccccccc-1111-2222-3333-dddddddddddd", Name:$pv}}|tojson)}}'
        ;;
      *' get persistentvolumeclaim sign-in-v2 '*)
        if [[ "${ADOPTION_CASE}" == different-copy ]]; then uid=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee; fi
        jq -n --arg uid "${uid}" --arg pv "${pv}" '
          {metadata:{uid:$uid, annotations:{"kustomize.toolkit.fluxcd.io/prune":"disabled",
            "storage.platform.devantler.tech/sign-in-copy-owner":"111:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
            labels:{"velero.io/exclude-from-backup":"true"}},
           spec:{storageClassName:"longhorn-v2", volumeName:$pv},
           status:{phase:"Bound", capacity:{storage:"1Gi"}}}'
        ;;
      *' get persistentvolume '*)
        policy=Retain
        if [[ "${ADOPTION_CASE}" == not-retained ]]; then policy=Delete; fi
        jq -n --arg uid "${uid}" --arg pv "${pv}" --arg policy "${policy}" '
          {metadata:{uid:"bbbbbbbb-1111-2222-3333-cccccccccccc", name:$pv},
           spec:{claimRef:{uid:$uid, namespace:"codex-engineer", name:"sign-in-v2"},
             persistentVolumeReclaimPolicy:$policy, csi:{driver:"driver.longhorn.io", volumeHandle:$pv}},
           status:{phase:"Bound"}}'
        ;;
      *' get volumes.longhorn.io '*)
        engine=v2
        if [[ "${ADOPTION_CASE}" == wrong-engine ]]; then engine=v1; fi
        jq -n --arg pv "${pv}" --arg engine "${engine}" '
          {metadata:{uid:"cccccccc-1111-2222-3333-dddddddddddd", name:$pv},
           spec:{dataEngine:$engine}, status:{state:"detached"}}'
        ;;
      *) exit 2 ;;
    esac
    ;;
  *) exit 2 ;;
esac
STUB
cat >"${work}/bin/sleep" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$1" >>"${STUB_READS}/inventory-retry-delays"
STUB
chmod +x "${work}/bin/kubectl" "${work}/bin/sleep"
export PATH="${work}/bin:${PATH}"
export PLATFORM_MANIFEST_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa

# The optional third argument makes the stub answer a second live read of an
# object differently from the first, as a layer applying it in between would.
verify() {
  rm -rf "${work}/reads"
  mkdir "${work}/reads"
  local cohort="${4:-agents}"
  ADOPTION_PHASE="${1}" ADOPTION_CASE="${2}" ADOPTION_RACE="${3:-}" STUB_READS="${work}/reads" \
    RECOVERY_SOURCE_SHA="${5:-}" \
    bash "${root}/scripts/verify-flux-handoff.sh" \
    "${1}" "${work}/snapshot" "${cohort}"
}

verify before-publish handoff-valid '' infrastructure-tenants
verify after-reconcile handoff-valid '' infrastructure-tenants
if verify before-publish handoff-no-rendered-protection '' infrastructure-tenants; then
  printf 'Accepted an infrastructure tenant handoff without rendered prune protection\n' >&2
  exit 1
fi
for bad in duplicate third-owner missing stale; do
  if verify after-reconcile "handoff-${bad}" '' infrastructure-tenants; then
    printf 'Accepted unsettled infrastructure tenant Flux inventory: %s\n' "${bad}" >&2
    exit 1
  fi
done
verify before-publish handoff-testkube-settled '' testkube
verify before-publish handoff-testkube-valid '' testkube
verify after-reconcile handoff-testkube-valid '' testkube
# Naming the API version spares kubectl a full discovery download per read.
if [[ -e "${work}/reads/reads-without-version" ]]; then
  printf 'Read a type without its API version\n' >&2
  exit 1
fi
# A version the cluster does not serve yet is read by its group instead.
verify before-publish handoff-testkube-valid version-unserved testkube
verify after-reconcile handoff-testkube-valid version-unserved testkube
if [[ "$(<"${work}/reads/reads-without-version")" != helmrelease.helm.toolkit.fluxcd.io ]]; then
  printf 'Did not read an unserved API version by its group\n' >&2
  exit 1
fi
if verify before-publish handoff-testkube-rollback '' testkube; then
  printf 'Accepted the rollback Testkube owner outside signed recovery\n' >&2
  exit 1
fi
recovery_sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
verify before-publish handoff-testkube-rollback '' testkube "$recovery_sha"
if verify after-reconcile handoff-testkube-rollback '' testkube; then
  printf 'Accepted Testkube rollback without the recovery source after reconciliation\n' >&2
  exit 1
fi
verify after-reconcile handoff-testkube-rollback '' testkube "$recovery_sha"
[[ $(<"${work}/reads/inventory-retry-delays") == $'5\n5' ]]
# A retried recovery can first see the destination label, before Operations finishes.
verify before-publish handoff-testkube-settled '' testkube "$recovery_sha"
verify after-reconcile handoff-testkube-rollback '' testkube "$recovery_sha"
[[ $(<"${work}/reads/inventory-retry-delays") == $'5\n5' ]]
if verify before-publish handoff-testkube-rollback-unprotected '' testkube "$recovery_sha"; then
  printf 'Accepted the rollback Testkube owner without pruning protection\n' >&2
  exit 1
fi
verify before-publish handoff-testkube-rollback '' testkube "$recovery_sha"
for bad in duplicate replaced; do
  if verify after-reconcile "handoff-testkube-rollback-${bad}" '' testkube "$recovery_sha"; then
    printf 'Accepted an unsafe Testkube rollback: %s\n' "$bad" >&2
    exit 1
  fi
done
verify before-publish handoff-testkube-valid '' testkube
for bad in unprotected unexpected-owner; do
  if verify before-publish "handoff-testkube-${bad}" '' testkube; then
    printf 'Accepted an unsafe Testkube predecessor: %s\n' "${bad}" >&2
    exit 1
  fi
done
for bad in duplicate stale replaced; do
  if verify after-reconcile "handoff-testkube-${bad}" '' testkube; then
    printf 'Accepted an unsettled Testkube handoff: %s\n' "${bad}" >&2
    exit 1
  fi
done
verify before-publish handoff-tenant-binding-new '' infrastructure-tenants
verify before-publish handoff-tenant-binding-new parallel-reads infrastructure-tenants
if [[ ! -e "${work}/reads/provider-reread" ]]; then
  printf 'The handoff did not re-read the absent ProviderConfig after the inventory\n' >&2
  exit 1
fi
cp "${work}/snapshot" "${work}/previous-snapshot"
if verify before-publish handoff-tenant-binding-new parallel-first-read-fails infrastructure-tenants; then
  printf 'Accepted a pre-publication handoff after a named object read failed\n' >&2
  exit 1
fi
if [[ ! -e "${work}/reads/provider-finished" ]] || ! cmp -s "${work}/previous-snapshot" "${work}/snapshot"; then
  printf 'A failed pre-publication read left a worker running or replaced the snapshot\n' >&2
  exit 1
fi
verify before-publish handoff-tenant-binding-new '' infrastructure-tenants
verify after-reconcile handoff-tenant-binding-new parallel-reads infrastructure-tenants
if verify after-reconcile handoff-tenant-binding-new parallel-first-read-fails infrastructure-tenants; then
  printf 'Accepted a handoff after a named object read failed\n' >&2
  exit 1
fi
if [[ ! -e "${work}/reads/provider-finished" ]]; then
  printf 'A failed named read ended the handoff before its sibling finished\n' >&2
  exit 1
fi
if verify before-publish handoff-tenant-binding-inventoried '' infrastructure-tenants; then
  printf 'Accepted a missing tenant ProviderConfig already recorded in Flux inventory\n' >&2
  exit 1
fi
verify before-publish handoff-tenant-added '' infrastructure-tenants
verify after-reconcile handoff-tenant-added '' infrastructure-tenants
if verify before-publish handoff-tenant-added-inventoried '' infrastructure-tenants; then
  printf 'Accepted a missing tenant object already recorded in Flux inventory\n' >&2
  exit 1
fi
verify before-publish valid
verify after-reconcile valid
for bad in no-journal unfinished different-copy not-retained wrong-engine; do
  if verify before-publish "${bad}"; then
    printf 'Accepted invalid first adoption: %s\n' "${bad}" >&2
    exit 1
  fi
done

verify before-publish blocked-apply-failed-protection
verify after-reconcile already-released-protection
verify before-publish blocked-infrastructure-dry-run-protection
verify after-reconcile already-released-protection
verify before-publish blocked-infrastructure-build-protection
verify after-reconcile already-released-protection
verify before-publish blocked-controller-build-protection
verify after-reconcile already-released-protection
verify before-publish blocked-controller-health-settled-protection
verify after-reconcile already-released-protection
verify before-publish blocked-controller-checking-current-protection
verify after-reconcile already-released-protection
for bad in blocked-mixed-protection blocked-duplicate-protection blocked-stale-protection \
  blocked-unverified-protection blocked-non-dry-run-protection blocked-still-protected-protection \
  blocked-missing-store blocked-controller-health-no-healthy-protection \
  blocked-controller-build-other-revision-protection blocked-controller-build-stale-protection \
  blocked-controller-health-stale-protection blocked-infrastructure-mixed-prior-protection \
  blocked-controller-checking-applying-protection blocked-controller-checking-other-revision-protection \
  blocked-controller-checking-stale-protection \
  blocked-infrastructure-stale-controller-protection blocked-infrastructure-wrong-dependency-protection \
  blocked-infrastructure-not-dry-run-protection blocked-infrastructure-duplicate-protection \
  blocked-infrastructure-build-other-revision-protection blocked-infrastructure-build-stale-protection \
  blocked-infrastructure-artifact-protection blocked-infrastructure-no-dependency-protection \
  blocked-infrastructure-still-protected-protection blocked-infrastructure-unverified-protection \
  blocked-infrastructure-missing-store; do
  if verify before-publish "${bad}"; then
    printf 'Accepted invalid ownership evidence after a failed apply: %s\n' "${bad}" >&2
    exit 1
  fi
done
for bad in no-final-owner new-uid; do
  if verify after-reconcile "${bad}"; then
    printf 'Accepted invalid adoption readback: %s\n' "${bad}" >&2
    exit 1
  fi
done

verify before-publish new-store
verify after-reconcile new-store
if verify after-reconcile absent-after-store; then
  printf 'Accepted a new store that did not reconcile\n' >&2
  exit 1
fi
for bad in missing-store stale-store unverified-store forbidden-store; do
  if verify before-publish "${bad}"; then
    printf 'Accepted missing state without proof of a first install: %s\n' "${bad}" >&2
    exit 1
  fi
done

verify before-publish release-protection
verify after-reconcile release-protection
for bad in replaced-protection unowned-protection still-protected-protection; do
  if verify after-reconcile "${bad}"; then
    printf 'Accepted invalid pruning readback: %s\n' "${bad}" >&2
    exit 1
  fi
done
verify before-publish already-released-protection
verify before-publish controllers-progressing-existing-protection inventory-settles
[[ "$(cat "${work}/reads/inventory-retry-delays")" == 2 ]]
if verify before-publish controllers-progressing-existing-protection; then
  printf 'Accepted Flux inventories while controllers were still reconciling\n' >&2
  exit 1
fi
[[ "$(cat "${work}/reads/inventory-retry-delays")" == $'2\n2\n2' ]]
if verify before-publish previous-owner-protection; then
  printf 'Released prune protection while the prior owner still recorded the object\n' >&2
  exit 1
fi

verify before-publish apps-health-failed-existing-protection
verify after-reconcile already-released-protection
verify before-publish apps-new-generation-existing-protection
verify after-reconcile already-released-protection
verify before-publish apps-health-checking-existing-protection
verify after-reconcile already-released-protection
for bad in apps-health-failed-release-protection apps-health-failed-new-store apps-stale-existing-protection \
  apps-unobserved-existing-protection apps-apply-failed-existing-protection apps-duplicate-existing-protection \
  apps-stale-source-existing-protection apps-stale-infrastructure-existing-protection \
  apps-health-checking-applying-existing-protection apps-health-checking-other-revision-existing-protection \
  apps-health-checking-stale-existing-protection; do
  if verify before-publish "${bad}"; then
    printf 'Accepted invalid ownership evidence while Apps was unhealthy: %s\n' "${bad}" >&2
    exit 1
  fi
done

# Infrastructure applied this revision, then failed or is retrying its health check, while apps waits
# at the revision both last applied. Every recovery deploy stopped here on 7 December 2026.
verify before-publish blocked-infrastructure-health-failed-protection
verify after-reconcile already-released-protection
verify before-publish blocked-infrastructure-health-checking-protection
verify after-reconcile already-released-protection
verify before-publish blocked-infrastructure-health-tenant-settled-protection
verify before-publish blocked-infrastructure-health-tenant-new-protection
verify before-publish blocked-infrastructure-health-tenant-failed-protection
verify before-publish blocked-infrastructure-health-tenant-stalwart-protection
for bad in blocked-infrastructure-health-applying-protection blocked-infrastructure-health-other-revision-protection \
  blocked-infrastructure-health-stale-protection blocked-infrastructure-health-unattempted-protection \
  blocked-infrastructure-health-other-prior-protection blocked-infrastructure-health-no-dependency-protection \
  blocked-infrastructure-health-stale-controller-protection blocked-infrastructure-health-apps-attempted-protection \
  blocked-infrastructure-health-mixed-prior-protection blocked-infrastructure-health-apps-ready-protection \
  blocked-infrastructure-health-apps-other-reason-protection blocked-infrastructure-health-apps-new-generation-protection \
  blocked-infrastructure-health-wrong-dependency-protection blocked-infrastructure-health-duplicate-protection \
  blocked-infrastructure-health-unverified-protection blocked-infrastructure-health-still-protected-protection \
  blocked-infrastructure-health-missing-store blocked-infrastructure-health-tenant-missing-protection \
  blocked-infrastructure-health-tenant-wrong-source-protection blocked-infrastructure-health-tenant-other-reason-protection \
  blocked-infrastructure-health-tenant-stale-condition-protection blocked-infrastructure-health-tenant-failed-unrelated-protection \
  blocked-infrastructure-health-tenant-stalwart-wrong-blocker-protection \
  blocked-infrastructure-health-tenant-duplicate-protection; do
  if verify before-publish "${bad}"; then
    printf 'Accepted invalid ownership evidence while Infrastructure was unhealthy: %s\n' "${bad}" >&2
    exit 1
  fi
done

# Flux saves a running health check's conditions before the inventory it applied, so the
# inventories can be read between those writes, after the apply changed the live object.
verify before-publish new-store
for race in 'new-store appeared' 'apps-health-checking-existing-protection owner-moved' \
  'blocked-infrastructure-health-checking-protection owner-moved'; do
  read -r case change <<<"${race}"
  if verify before-publish "${case}" "${change}"; then
    printf 'Accepted an object that a layer applied while the guard read it: %s %s\n' "${case}" "${change}" >&2
    exit 1
  fi
done
