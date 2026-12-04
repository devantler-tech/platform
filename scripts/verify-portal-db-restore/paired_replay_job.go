package main

import "regexp"

const (
	pairedReplayJobName  = "replay-customer-removals"
	pairedReplayInputDir = "/run/customer-removal"
	pairedReplayInput    = "replay.json"
	pairedReplaySecret   = "customer-removal-replay"
	pairedReplayDeadline = 540
)

var pairedReplayImage = regexp.MustCompile(`^ghcr\.io/devantler-tech/business-site@sha256:[a-f0-9]{64}$`)

var pairedReplayInputFiles = [...]string{
	pairedReplayInput, "database.dsn", "database-ca.crt", "provider-ca.crt",
	"provider-guard.json", "provider-writer.json", "journal.json",
}

// The protected caller supplies the image from its verified runtime publication
// and creates the run's input Secret separately. Rendering grants nothing.
func pairedReplayJobPlan(run, image string) (object, error) {
	if !digits.MatchString(run) || !pairedReplayImage.MatchString(image) {
		return nil, errRefused
	}
	namespace := pairedRestoreNamespace + run
	podMetadata := object{"labels": pairedReplayLabels(run)}
	podSpec := restrictedFixturePod(65532)
	podSpec["serviceAccountName"] = pairedRestoreReader
	podSpec["restartPolicy"] = "Never"
	podSpec["containers"] = []any{object{
		"name": "replay", "image": image,
		"args": []any{"--replay-customer-removals-projection", pairedReplayInputDir + "/" + pairedReplayInput},
		"resources": object{
			"requests": object{"cpu": "50m", "memory": "128Mi"},
			"limits":   object{"memory": "256Mi"},
		},
		"securityContext": restrictedFixtureContainer(),
		"volumeMounts": []any{
			object{"name": "restore-control", "mountPath": "/run/customer-restore-control", "readOnly": true},
			object{"name": "replay-input", "mountPath": pairedReplayInputDir, "readOnly": true},
		},
	}}
	podSpec["volumes"] = pairedReplayVolumes()
	return object{
		"apiVersion": "batch/v1", "kind": "Job", "metadata": metadata(pairedReplayJobName, namespace, run),
		"spec": object{
			"backoffLimit": 0, "activeDeadlineSeconds": pairedReplayDeadline, "parallelism": 1, "completions": 1,
			"template": object{"metadata": podMetadata, "spec": podSpec},
		},
	}, nil
}

func pairedReplayVolumes() []any {
	items := make([]any, 0, len(pairedReplayInputFiles))
	for _, file := range pairedReplayInputFiles {
		items = append(items, object{"key": file, "path": file})
	}
	return []any{
		object{"name": "restore-control", "projected": object{
			"defaultMode": 0440,
			"sources": []any{
				object{"serviceAccountToken": object{"path": "token", "expirationSeconds": 600}},
				object{"configMap": object{"name": "kube-root-ca.crt", "items": []any{object{"key": "ca.crt", "path": "ca.crt"}}}},
				object{"downwardAPI": object{"items": []any{
					object{"path": "namespace", "fieldRef": object{"apiVersion": "v1", "fieldPath": "metadata.namespace"}},
				}}},
			},
		}},
		object{"name": "replay-input", "secret": object{
			"secretName": pairedReplaySecret, "defaultMode": 0440, "items": items,
		}},
	}
}
