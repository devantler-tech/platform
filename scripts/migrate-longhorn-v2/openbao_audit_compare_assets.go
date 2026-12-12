package main

import (
	_ "embed"
	"strings"
)

const (
	openBaoAuditCompareName    = "compare-audit"
	openBaoAuditBaselineWorker = "platform.devantler.tech/baseline-worker"
)

//go:embed openbao_audit_replay_payload.sh
var openBaoAuditCompareScript string

func openBaoAuditComparePod(run string) (object, error) {
	if !validCanonicalRunID(run) {
		return nil, errOpenBaoAuditArchive
	}
	volumes := []any{
		object{"name": "original", "persistentVolumeClaim": object{"claimName": openBaoAuditOriginalClaim, "readOnly": true}},
		object{"name": "restored", "persistentVolumeClaim": object{"claimName": openBaoAuditRestoreClaim, "readOnly": true}},
	}
	mounts := []any{
		object{"name": "original", "mountPath": "/audit-original", "readOnly": true},
		object{"name": "restored", "mountPath": "/audit-restored", "readOnly": true},
	}
	reader := openBaoVolumeContainer("verify", openBaoAuditCompareCommand(), mounts)
	spec := object{
		"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"activeDeadlineSeconds": float64(3600),
		"nodeSelector":          object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64", openBaoAuditBaselineWorker: "true"},
		"affinity":              openBaoAuditBaselinePreference(),
		"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(100), "runAsGroup": float64(1000),
			"seccompProfile": object{"type": "RuntimeDefault"}},
		"containers": []any{reader}, "volumes": volumes,
	}
	return object{"apiVersion": "v1", "kind": "Pod", "metadata": object{
		"name": openBaoAuditCompareName, "namespace": openBaoAuditRestoreNamespacePrefix + run,
		"labels": object{openBaoAuditRestoreOwner: run, "velero.io/exclude-from-backup": "true"},
	}, "spec": spec}, nil
}

// Declare the production scheduler preference so admission leaves both replay
// Pod shapes unchanged.
func openBaoAuditBaselinePreference() object {
	return object{"nodeAffinity": object{
		"preferredDuringSchedulingIgnoredDuringExecution": []any{
			object{"weight": float64(100), "preference": object{
				"matchExpressions": []any{object{"key": "ksail.io/autoscaled", "operator": "DoesNotExist"}},
			}},
		},
	}}
}

func openBaoAuditCompareCommand() []any {
	return []any{"bash", "-ec", strings.TrimSpace(openBaoAuditCompareScript) + "\nverify_openbao_audit_replay\nexec sleep 3600"}
}
