package main

import (
	"maps"
	"reflect"
	"strings"
	"testing"
)

func TestFleetDMTemplateAdoptionPreservesServingShapeAndHelmOwner(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	owner := benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLController,
		UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"}
	sts := fleetDMTemplateAdoptionFixture(owner)
	target, err := fleetDMV2ControllerReplacement(sts, owner, run, source)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(value(sts, "spec", "template"), value(target, "spec", "template")) ||
		!reflect.DeepEqual(value(sts, "spec", "selector"), value(target, "spec", "selector")) ||
		!reflect.DeepEqual(value(sts, "spec", "persistentVolumeClaimRetentionPolicy"),
			value(target, "spec", "persistentVolumeClaimRetentionPolicy")) ||
		!reflect.DeepEqual(value(sts, "metadata", "labels"), value(target, "metadata", "labels")) ||
		text(target, "spec", "updateStrategy", "type") != "OnDelete" ||
		text(target, "metadata", "annotations", "meta.helm.sh/release-name") != fleetDMNamespace ||
		text(target, "metadata", "annotations", fleetDMTemplateAdoptionOwner) != run+":"+source ||
		value(target, "metadata", "uid") != nil || value(target, "status") != nil {
		t.Fatal("controller replacement changed the serving spec, retention or Helm ownership")
	}
	oldTemplates := value(sts, "spec", "volumeClaimTemplates").([]any)
	newTemplates := value(target, "spec", "volumeClaimTemplates").([]any)
	if text(oldTemplates[0].(object), "spec", "storageClassName") != "hcloud" ||
		text(newTemplates[0].(object), "spec", "storageClassName") != "longhorn-v2" {
		t.Fatal("the target must change only its own claim template")
	}
	for _, drift := range []string{"UID", "ready", "retain", "helm ownership", "finalizer"} {
		t.Run(drift, func(t *testing.T) {
			original := fleetDMTemplateAdoptionFixture(owner)
			switch drift {
			case "UID":
				valueObject(original, "metadata")["uid"] = "94ebec25-77de-4a46-8b10-a06a258ff6aa"
			case "ready":
				valueObject(original, "status")["readyReplicas"] = float64(0)
			case "retain":
				valueObject(original, "spec", "persistentVolumeClaimRetentionPolicy")["whenDeleted"] = "Delete"
			case "helm ownership":
				valueObject(original, "metadata", "annotations")["meta.helm.sh/release-name"] = "unrelated"
			case "finalizer":
				valueObject(original, "metadata")["finalizers"] = []any{"some.example/controller-protection"}
			}
			if _, err := fleetDMV2ControllerReplacement(original, owner, run, source); err == nil {
				t.Fatal("the adoption accepted drift in the original controller")
			}
		})
	}
}

func fleetDMTemplateAdoptionFixture(identity benchmarkResource) object {
	return object{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": object{"name": identity.Name, "namespace": identity.Namespace, "uid": identity.UID,
			"resourceVersion": "2", "generation": float64(3),
			"labels": object{"helm.toolkit.fluxcd.io/name": fleetDMNamespace, "helm.toolkit.fluxcd.io/namespace": fleetDMNamespace,
				"app.kubernetes.io/managed-by": "Helm"},
			"annotations": object{"meta.helm.sh/release-name": fleetDMNamespace, "meta.helm.sh/release-namespace": fleetDMNamespace}},
		"spec": object{"replicas": float64(1), "serviceName": fleetDMMySQLController,
			"selector":                             object{"matchLabels": object{"app.kubernetes.io/name": "mysql"}},
			"template":                             object{"metadata": object{"labels": object{"app.kubernetes.io/name": "mysql"}}},
			"updateStrategy":                       object{"type": "RollingUpdate", "rollingUpdate": object{"partition": float64(0)}},
			"persistentVolumeClaimRetentionPolicy": object{"whenDeleted": "Retain", "whenScaled": "Retain"},
			"volumeClaimTemplates": []any{object{
				"metadata": object{"name": "data"},
				"spec":     object{"storageClassName": "hcloud", "resources": object{"requests": object{"storage": "20Gi"}}},
			}}},
		"status": object{"readyReplicas": float64(1), "currentRevision": "current-mysql",
			"updateRevision": "current-mysql", "observedGeneration": float64(3)},
	}
}

func TestFleetDMTemplateHelmActivationKeepsFluxFenced(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	owner := benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMNamespace,
		UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"}
	release := object{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": object{"name": owner.Name, "namespace": owner.Namespace, "uid": owner.UID, "resourceVersion": "12",
			"annotations": object{fleetDMPauseOwner: run + ":" + source, fleetDMFluxReconcile: "disabled"}},
		"spec": object{"suspend": true, "chart": object{"spec": object{"version": fleetDMMySQLChartVersion}},
			"values": object{"mysql": object{"primary": object{"persistence": object{"storageClass": "hcloud"}}}}},
		"status": object{"lastAttemptedRevision": fleetDMMySQLChartVersion},
	}
	for _, explicit := range []bool{false, true} {
		changes, err := fleetDMTemplateHelmActivationChanges(release, owner, run, source, explicit)
		if err != nil || len(changes) != 6 || text(changes[4], "value") != "longhorn-v2" ||
			text(changes[5], "path") != "/spec/suspend" {
			t.Fatal("only the owned release may resume using the V2 template")
		}
		for _, change := range changes[:4] {
			if text(change, "op") != "test" {
				t.Fatal("the patch may not alter the ongoing Flux custody fence")
			}
		}
		if explicit && (text(changes[5], "op") != "replace" || value(changes[5], "value") != false) ||
			!explicit && text(changes[5], "op") != "remove" {
			t.Fatal("the prior suspend field shape must be restored")
		}
	}
	valueObject(release, "metadata", "annotations")[fleetDMPauseOwner] = "foreign"
	if _, err := fleetDMTemplateHelmActivationChanges(release, owner, run, source, false); err == nil {
		t.Fatal("another owner may not release the pause")
	}
}

func TestFleetDMTemplateAdoptionRestoresRollingUpdateOnlyForTheSameRunningPod(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	original := fleetDMServingV2{
		Controller: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLController,
			UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"},
		Pod: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLPod,
			UID: "94ebec25-77de-4a46-8b10-a06a258ff6ab"},
		Node: "prod-worker-1", Revision: "current-mysql",
		Process: "containerd://" + strings.Repeat("e", 64), StartedAt: "2026-01-02T03:04:05Z",
	}
	sts := fleetDMTemplateAdoptionFixture(original.Controller)
	desired, err := fleetDMV2ControllerReplacement(sts, original.Controller, run, source)
	if err != nil {
		t.Fatal(err)
	}
	current := maps.Clone(desired)
	metadata := maps.Clone(valueObject(desired, "metadata"))
	metadata["uid"], metadata["resourceVersion"], metadata["generation"] = "94ebec25-77de-4a46-8b10-a06a258ff6bb", "14", float64(1)
	current["metadata"] = metadata
	current["status"] = object{"readyReplicas": float64(1), "currentRevision": original.Revision,
		"updateRevision": original.Revision, "observedGeneration": float64(1)}
	pod := fleetDMTemplateServingPod(original, benchmarkIdentity(current))
	strategy := valueObject(sts, "spec", "updateStrategy")
	changes, err := fleetDMRestoreTemplateRollingUpdate(current, desired, pod, original, strategy)
	if err != nil || len(changes) != 2 || !reflect.DeepEqual(value(changes[1], "value"), strategy) {
		t.Fatal("the normal rollout can resume for the unchanged serving Pod")
	}
	valueObject(current, "status")["updateRevision"] = "will-trigger-restart"
	if _, err := fleetDMRestoreTemplateRollingUpdate(current, desired, pod, original, strategy); err == nil {
		t.Fatal("the change may not restore a strategy that would restart the serving Pod")
	}
}

func TestFleetDMControllerOrphanRequiresTheExactServingPodAndUnownedV2Claim(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	original := fleetDMServingV2{
		Controller: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLController,
			UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"},
		Pod: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLPod,
			UID: "94ebec25-77de-4a46-8b10-a06a258ff6ab"},
		Node: "prod-worker-1", Revision: "current-mysql",
		Process: "containerd://" + strings.Repeat("e", 64), StartedAt: "2026-01-02T03:04:05Z",
	}
	claim := benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLClaim,
		UID: "94ebec25-77de-4a46-8b10-a06a258ff6ac"}
	const pv = "fleetdm-bound-v2"
	for _, drift := range []string{"none", "foreign claim owner", "replaced claim", "wrong PV", "foreign Pod owner", "restarted Pod"} {
		t.Run(drift, func(t *testing.T) {
			sts := fleetDMTemplateAdoptionFixture(original.Controller)
			pod := fleetDMTemplateServingPod(original, original.Controller)
			activeClaim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
				"metadata": object{"name": claim.Name, "namespace": claim.Namespace, "uid": claim.UID, "resourceVersion": "8"},
				"spec":     object{"volumeName": pv, "storageClassName": "longhorn-v2"},
				"status":   object{"phase": "Bound"}}
			switch drift {
			case "foreign claim owner":
				valueObject(activeClaim, "metadata")["ownerReferences"] = []any{object{"uid": "foreign"}}
			case "replaced claim":
				valueObject(activeClaim, "metadata")["uid"] = "94ebec25-77de-4a46-8b10-a06a258ff6ad"
			case "wrong PV":
				valueObject(activeClaim, "spec")["volumeName"] = "wrong-target"
			case "foreign Pod owner":
				value(pod, "metadata", "ownerReferences").([]any)[0].(object)["uid"] = "foreign"
			case "restarted Pod":
				value(pod, "status", "containerStatuses").([]any)[0].(object)["containerID"] = "different-process"
			}
			err := qualifyFleetDMTemplateOrphan(sts, pod, activeClaim, original, claim, pv, run, source)
			if (err == nil) != (drift == "none") {
				t.Fatalf("unexpected orphan qualification: %v", err)
			}
		})
	}
}

func TestFleetDMTemplateRecreationRequiresOriginalOrphanedDependents(t *testing.T) {
	const uid = "94ebec25-77de-4a46-8b10-a06a258ff6"
	original := fleetDMServingV2{
		Controller: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLController, UID: uid + "af"},
		Pod:        benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLPod, UID: uid + "ab"},
		Node:       "prod-worker-1", Revision: "current-mysql",
		Process: "containerd://" + strings.Repeat("e", 64), StartedAt: "2026-01-02T03:04:05Z",
	}
	claim := benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLClaim, UID: uid + "ac"}
	revision := benchmarkResource{Namespace: fleetDMNamespace, Name: original.Revision, UID: uid + "ae"}
	const pv = "fleetdm-bound-v2"
	for _, drift := range []string{"none", "controller exists", "pod still owned", "revision still owned",
		"missing revision", "replacement revision", "replacement pod", "restarted pod", "rebound claim"} {
		t.Run(drift, func(t *testing.T) {
			pod := fleetDMTemplateServingPod(original, original.Controller)
			delete(valueObject(pod, "metadata"), "ownerReferences")
			activeClaim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
				"metadata": object{"name": claim.Name, "namespace": claim.Namespace, "uid": claim.UID, "resourceVersion": "8"},
				"spec":     object{"volumeName": pv, "storageClassName": "longhorn-v2"},
				"status":   object{"phase": "Bound"}}
			currentRevision := object{"apiVersion": "apps/v1", "kind": "ControllerRevision",
				"metadata": object{"name": revision.Name, "namespace": revision.Namespace, "uid": revision.UID, "resourceVersion": "9"}}
			var controller object
			switch drift {
			case "controller exists":
				controller = fleetDMTemplateAdoptionFixture(original.Controller)
			case "pod still owned":
				pod = fleetDMTemplateServingPod(original, original.Controller)
			case "revision still owned":
				valueObject(currentRevision, "metadata")["ownerReferences"] = []any{object{"uid": original.Controller.UID}}
			case "missing revision":
				currentRevision = nil
			case "replacement revision":
				valueObject(currentRevision, "metadata")["uid"] = uid + "ad"
			case "replacement pod":
				valueObject(pod, "metadata")["uid"] = uid + "ad"
			case "restarted pod":
				value(pod, "status", "containerStatuses").([]any)[0].(object)["containerID"] = "different-process"
			case "rebound claim":
				valueObject(activeClaim, "spec")["volumeName"] = "other-volume"
			}
			if got := fleetDMOrphanedTemplateMatches(controller, pod, activeClaim, currentRevision, original, claim, revision, pv); got != (drift == "none") {
				t.Fatalf("unexpected recreation qualification: %t", got)
			}
		})
	}
}

func TestFleetDMTemplateKeepsTheSameReviewedPatchedMySQLProcess(t *testing.T) {
	const patchedTag = "docker.io/library/mysql:8.4.11"
	const patchedDigest = "docker.io/library/mysql@sha256:0f51e63e537a1f176423fa03ef559aabe6fa4372a53160a44bc7e75da7d15364"
	original := fleetDMServingV2{
		Controller: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLController,
			UID: "94ebec25-77de-4a46-8b10-a06a258ff6af"},
		Pod: benchmarkResource{Namespace: fleetDMNamespace, Name: fleetDMMySQLPod,
			UID: "94ebec25-77de-4a46-8b10-a06a258ff6ab"},
		Node: "prod-worker-1", Revision: "patched-mysql",
		Process: "containerd://" + strings.Repeat("e", 64), StartedAt: "2026-01-02T03:04:05Z",
		MySQLImage: patchedDigest,
	}
	pod := fleetDMTemplateServingPod(original, original.Controller)
	container := value(pod, "spec", "containers").([]any)[0].(object)
	container["image"] = patchedTag
	status := value(pod, "status", "containerStatuses").([]any)[0].(object)
	status["imageID"] = patchedDigest
	if !fleetDMAdoptedPodUnchanged(pod, original.Controller, original) {
		t.Fatal("the current reviewed patch release must be preserved through template adoption")
	}
	status["imageID"] = fleetDMMySQLImage
	if fleetDMAdoptedPodUnchanged(pod, original.Controller, original) {
		t.Fatal("a different digest changed the serving process")
	}
	status["imageID"] = patchedDigest
	container["image"] = "docker.io/library/mysql:8.4.12"
	if fleetDMAdoptedPodUnchanged(pod, original.Controller, original) {
		t.Fatal("an unreviewed declaration changed the serving process")
	}
	image := object{"repository": "docker.io/library/mysql", "tag": "8.4.11"}
	release := object{"spec": object{"values": object{"mysql": object{"image": image}}}}
	if !original.matchesReleaseImage(release) {
		t.Fatal("the adoption must retain the current Helm image declaration")
	}
	image["tag"] = "8.4.12"
	if original.matchesReleaseImage(release) {
		t.Fatal("Helm may not start a different image during template activation")
	}
}

func TestFleetDMServingRevisionAdmitsOnlyTheReviewedPatchForTemplateAdoption(t *testing.T) {
	original := fleetDMMySQLSource{Revision: "cutover-mysql", Generation: 3}
	for _, trial := range []struct {
		name, revision, tag, image string
		generation                 float64
		adopting, want             bool
	}{
		{"original cutover", original.Revision, "docker.io/library/mysql:8.4.10", "", 5, false, true},
		{"settled reviewed rollout", "patched-mysql", "docker.io/library/mysql:8.4.11", fleetDMReviewedMySQLPatch, 6, true, true},
		{"different rollout during cutover", "patched-mysql", "docker.io/library/mysql:8.4.11", "", 6, false, false},
		{"unapproved patch", "patched-mysql", "docker.io/library/mysql:8.4.12", "", 6, true, false},
		{"no generation advance", "patched-mysql", "docker.io/library/mysql:8.4.11", "", 5, true, false},
		{"another template used the old revision", original.Revision, "docker.io/library/mysql:8.4.10", "", 6, true, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			sts := object{
				"metadata": object{"generation": trial.generation},
				"status":   object{"currentRevision": trial.revision},
				"spec": object{"template": object{"spec": object{
					"containers": []any{object{"name": "mysql", "image": trial.tag}},
				}}},
			}
			revision, digest, ok := fleetDMServingRevision(sts, original, trial.adopting)
			if ok != trial.want || ok && (revision != trial.revision || digest != trial.image) {
				t.Fatalf("unexpected serving observation: revision=%q digest=%q admitted=%t", revision, digest, ok)
			}
		})
	}
}

func fleetDMTemplateServingPod(original fleetDMServingV2, owner benchmarkResource) object {
	return object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": original.Pod.Name, "namespace": original.Pod.Namespace, "uid": original.Pod.UID,
			"resourceVersion": "5", "labels": object{"controller-revision-hash": original.Revision},
			"ownerReferences": []any{object{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": owner.Name,
				"uid": owner.UID, "controller": true}}},
		"spec": object{"nodeName": original.Node,
			"volumes":    []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": fleetDMMySQLClaim}}},
			"containers": []any{object{"name": "mysql", "volumeMounts": []any{object{"name": "data", "mountPath": fleetDMMySQLDataDirectory}}}}},
		"status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{object{"name": "mysql", "ready": true, "imageID": fleetDMMySQLImage,
				"containerID": original.Process, "state": object{"running": object{"startedAt": original.StartedAt}}}}},
	}
}
