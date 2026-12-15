package main

const (
	corootPrometheusStageOwner     = "storage.platform.devantler.tech/coroot-prometheus-stage"
	corootPrometheusStageLabel     = "storage.platform.devantler.tech/coroot-prometheus-stage-run"
	corootPrometheusStageClaimStem = "coroot-prometheus-v2-"
	corootPrometheusStageProbeStem = "coroot-prometheus-stage-"
	corootPrometheusStageSize      = "20Gi"
	corootPrometheusStageBytes     = "21474836480"
)

func corootPrometheusStageMetadata(name, run, source string) object {
	return object{
		"name": name, "namespace": corootPrometheusNamespace,
		"annotations": object{corootPrometheusStageOwner: run + ":" + source},
		"labels":      object{corootPrometheusStageLabel: run},
	}
}

func corootPrometheusStageClaim(run, source string) object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": corootPrometheusStageMetadata(corootPrometheusStageClaimStem+run, run, source),
		"spec": object{
			"storageClassName": "longhorn-v2", "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": object{"storage": corootPrometheusStageSize}},
		},
	}
}

func matchesCorootPrometheusStageClaim(claim object, run, source string) bool {
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootPrometheusNamespace) &&
		text(claim, "metadata", "name") == corootPrometheusStageClaimStem+run &&
		text(claim, "metadata", "annotations", corootPrometheusStageOwner) == run+":"+source &&
		text(claim, "metadata", "labels", corootPrometheusStageLabel) == run &&
		value(claim, "metadata", "ownerReferences") == nil && providerRWOFilesystem(claim) &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		text(claim, "spec", "resources", "requests", "storage") == corootPrometheusStageSize &&
		value(claim, "spec", "selector") == nil && value(claim, "spec", "volumeAttributesClassName") == nil &&
		value(claim, "spec", "dataSource") == nil && value(claim, "spec", "dataSourceRef") == nil
}

func corootPrometheusStageProbe(run, source, node string) object {
	const verify = `set -eu
test "$(id -u)" = 65534
test -w /destination
entries=$(find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -print)
test -z "$entries"
printf 'PROMETHEUS_V2_DESTINATION=READY\n'
trap 'exit 0' TERM INT
while :; do sleep 10; done
`
	return object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": corootPrometheusStageMetadata(corootPrometheusStageProbeStem+run, run, source),
		"spec": object{
			// A declared node affinity keeps the exact hostname placement
			// without the policy injecting a second scheduling preference.
			"affinity": object{"nodeAffinity": object{"requiredDuringSchedulingIgnoredDuringExecution": object{
				"nodeSelectorTerms": []any{object{
					"matchExpressions": []any{object{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{node}}},
				}},
			}}},
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"activeDeadlineSeconds": float64(720), "hostUsers": false,
			"securityContext": object{
				"runAsNonRoot": true, "runAsUser": float64(65534), "runAsGroup": float64(65534),
				"fsGroup": float64(65534), "fsGroupChangePolicy": "OnRootMismatch",
				"seccompProfile": object{"type": "RuntimeDefault"},
			},
			"volumes": []any{object{"name": "destination", "persistentVolumeClaim": object{"claimName": corootPrometheusStageClaimStem + run}}},
			"containers": []any{object{
				"name": "verify", "image": corootPrometheusImage, "imagePullPolicy": "IfNotPresent",
				"command":      []any{"/bin/sh", "-ec", verify},
				"volumeMounts": []any{object{"name": "destination", "mountPath": "/destination"}},
				"securityContext": object{
					"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
					"seLinuxOptions": object{}, "capabilities": object{"drop": []any{"ALL"}},
					"seccompProfile": object{"type": "RuntimeDefault"},
				},
				"resources": object{
					"requests": object{"cpu": "50m", "memory": "32Mi"},
					"limits":   object{"cpu": "200m", "memory": "64Mi"},
				},
			}},
		},
	}
}
