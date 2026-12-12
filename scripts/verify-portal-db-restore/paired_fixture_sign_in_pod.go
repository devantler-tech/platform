package main

// cspell:words devantler

const restoredSignInProgramDir = "/run/fixture-probe"

func restoredSignInPod(run, source, arch string) (object, error) {
	if !digits.MatchString(run) || !commit.MatchString(source) || arch != "amd64" && arch != "arm64" {
		return nil, refusal{"fixture-sign-in-pod-binding"}
	}
	namespace := pairedRestoreNamespace + run
	meta := metadata(pairedFixtureSignInProbe, namespace, run)
	meta["labels"] = object{ownerKey: run, "app.kubernetes.io/component": pairedFixtureSignInProbe}
	pod := restrictedFixturePod(1000)
	pod["serviceAccountName"] = pairedFixtureSignInProbe
	pod["restartPolicy"], pod["activeDeadlineSeconds"], pod["terminationGracePeriodSeconds"] = "Never", float64(240), float64(5)
	pod["nodeSelector"] = object{"kubernetes.io/arch": arch, "kubernetes.io/os": "linux"}
	pod["volumes"] = []any{
		object{"name": "inputs", "secret": object{
			"secretName": pairedFixtureSignInProbe, "defaultMode": float64(0440), "items": restoredSignInInputProjection(),
		}},
		object{"name": "program", "emptyDir": object{"sizeLimit": "16Mi"}},
	}
	pod["containers"] = []any{object{
		"name": "probe", "image": pairedEntryProbeImage, "command": []any{"sleep", "240"},
		"securityContext": restrictedFixtureContainer(), "resources": pairedFixtureWebResources(),
		"volumeMounts": []any{
			object{"name": "inputs", "mountPath": restoredSignInMount, "readOnly": true},
			object{"name": "program", "mountPath": restoredSignInProgramDir},
		},
		"env": []any{
			object{"name": "FIXTURE_POD_UID", "valueFrom": object{"fieldRef": object{"apiVersion": "v1", "fieldPath": "metadata.uid"}}},
			object{"name": "GITHUB_RUN_ID", "value": run},
			object{"name": "GITHUB_SHA", "value": source},
			object{"name": "GITHUB_REPOSITORY", "value": "devantler-tech/platform"},
			object{"name": "GITHUB_EVENT_NAME", "value": "workflow_dispatch"},
			object{"name": "GITHUB_REF", "value": "refs/heads/main"},
			object{"name": "GITHUB_RUN_ATTEMPT", "value": "1"},
			object{"name": "PORTAL_RESTORE_CONFIRM", "value": "verify-portal-db-restore"},
		},
	}}
	return object{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": pod}, nil
}

func restoredSignInInputProjection() []any {
	files := []any{object{"key": "run-id", "path": "run-id"}, object{"key": "customer-password", "path": "customer-password"}}
	for _, listener := range pairedEntryListeners {
		for _, suffix := range []string{".address", "-ca.crt"} {
			name := listener.workload.phase + suffix
			files = append(files, object{"key": name, "path": name})
		}
	}
	return files
}
