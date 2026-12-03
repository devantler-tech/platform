package main

import "regexp"

const (
	pairedReplayJobName  = "replay-customer-removals"
	pairedReplayInputDir = "/run/customer-removal"
	pairedReplayInput    = "replay.json"
)

var pairedReplayImage = regexp.MustCompile(`^ghcr\.io/devantler-tech/business-site@sha256:[a-f0-9]{64}$`)

// The protected caller supplies the image from its verified runtime publication
// and creates the run's input Secret separately. Rendering grants nothing.
func pairedReplayJobPlan(run, image string) (object, error) {
	if !digits.MatchString(run) || !pairedReplayImage.MatchString(image) {
		return nil, errRefused
	}
	namespace := pairedRestoreNamespace + run
	podMetadata := object{"labels": pairedReplayLabels(run)}
	podSpec := object{
		"serviceAccountName":           pairedRestoreReader,
		"automountServiceAccountToken": false,
		"enableServiceLinks":           false,
		"restartPolicy":                "Never",
		"dnsConfig":                    object{"options": []any{object{"name": "ndots", "value": "1"}}},
		"securityContext": object{
			"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
			"seccompProfile": object{"type": "RuntimeDefault"},
		},
		"containers": []any{object{
			"name": "replay", "image": image,
			"args": []any{"--replay-customer-removals-projection", pairedReplayInputDir + "/" + pairedReplayInput},
			"resources": object{
				"requests": object{"cpu": "50m", "memory": "128Mi"},
				"limits":   object{"memory": "256Mi"},
			},
			"securityContext": object{
				"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
				"capabilities": object{"drop": []any{"ALL"}},
			},
			"volumeMounts": []any{
				object{"name": "restore-control", "mountPath": "/run/customer-restore-control", "readOnly": true},
				object{"name": "replay-input", "mountPath": pairedReplayInputDir, "readOnly": true},
			},
		}},
		"volumes": pairedReplayVolumes(),
	}
	return object{
		"apiVersion": "batch/v1", "kind": "Job", "metadata": metadata(pairedReplayJobName, namespace, run),
		"spec": object{
			"backoffLimit": 0, "activeDeadlineSeconds": 540, "parallelism": 1, "completions": 1,
			"template": object{"metadata": podMetadata, "spec": podSpec},
		},
	}, nil
}

func pairedReplayVolumes() []any {
	files := []string{pairedReplayInput, "database.dsn", "database-ca.crt", "provider-ca.crt", "provider-guard.json", "provider-writer.json", "journal.json"}
	items := make([]any, 0, len(files))
	for _, file := range files {
		items = append(items, object{"key": file, "path": file})
	}
	return []any{
		object{"name": "restore-control", "projected": object{
			"defaultMode": 0440,
			"sources": []any{
				object{"serviceAccountToken": object{"path": "token", "expirationSeconds": 600}},
				object{"configMap": object{"name": "kube-root-ca.crt", "items": []any{object{"key": "ca.crt", "path": "ca.crt"}}}},
				object{"downwardAPI": object{"items": []any{
					object{"path": "namespace", "fieldRef": object{"fieldPath": "metadata.namespace"}},
				}}},
			},
		}},
		object{"name": "replay-input", "secret": object{
			"secretName": "customer-removal-replay", "defaultMode": 0440, "items": items,
		}},
	}
}
