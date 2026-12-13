package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// servingFixture binds the only persistent volume in the V2 serving pod.
func servingFixture() (object, object, object) {
	pod := object{"metadata": object{"name": "private-mail-0", "namespace": "private-mail", "uid": "serving-pod-uid", "labels": object{"statefulset.kubernetes.io/pod-name": "private-mail-0"}, "ownerReferences": []any{object{"kind": "StatefulSet", "name": "private-mail", "uid": "statefulset-uid", "controller": true}}},
		"spec": object{
			"containers": []any{object{"name": "private-mail", "image": fixtureImage, "volumeMounts": []any{object{"name": "v2-data", "mountPath": "/var/lib/stalwart-v2"}}}},
			"volumes": []any{
				object{"name": "v2-data", "persistentVolumeClaim": object{"claimName": "email-data-encrypted-v2"}},
				object{"name": "tmp", "emptyDir": object{}},
			},
		}, "status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}}}}
	child(pod, "status")["containerStatuses"] = []any{object{"name": "private-mail", "imageID": "runtime-mail", "ready": true, "restartCount": float64(0)}}
	pvc := object{"metadata": object{"name": "email-data-encrypted-v2", "namespace": "private-mail", "uid": "serving-claim-uid"}, "spec": object{"volumeName": "serving-volume", "storageClassName": "email-encrypted-v2", "resources": object{"requests": object{"storage": "2Gi"}}}, "status": object{"phase": "Bound"}}
	pv := object{"metadata": object{"name": "serving-volume", "uid": "serving-pv-uid"}, "spec": object{"claimRef": object{"namespace": "private-mail", "name": "email-data-encrypted-v2", "uid": "serving-claim-uid"}, "storageClassName": "email-encrypted-v2", "persistentVolumeReclaimPolicy": "Retain", "csi": object{"driver": "driver.longhorn.io", "volumeHandle": "serving-volume", "volumeAttributes": object{"dataEngine": "v2", "encrypted": "true", "numberOfReplicas": "3"}}}, "status": object{"phase": "Bound"}}
	return pod, pvc, pv
}

// The store moved to the encrypted claim on the cutover. The pre-cutover shape,
// a read-only data mount and the rollback claim are not the serving store.
func TestTheEncryptedClaimIsTheServingSource(t *testing.T) {
	pod, pvc, pv := servingFixture()
	if _, err := proveServingSource(pod, pvc, pv, fixtureImage); err != nil {
		t.Fatal("the encrypted serving store was refused:", err)
	}
	mutations := map[string]func(object, object, object){
		"pre-cutover-claim": func(p, c, v object) {
			child(items(child(p, "spec"), "volumes")[0], "persistentVolumeClaim")["claimName"] = "private-mail-data"
			child(c, "metadata")["name"] = "private-mail-data"
			child(c, "spec")["storageClassName"] = "longhorn-wffc"
			child(child(v, "spec"), "claimRef")["name"] = "private-mail-data"
		},
		"unencrypted-class": func(_, c, _ object) { child(c, "spec")["storageClassName"] = "longhorn-wffc" },
		"v1-engine":         func(_, _, v object) { child(child(child(v, "spec"), "csi"), "volumeAttributes")["dataEngine"] = "v1" },
		"nonretained-pv":    func(_, _, v object) { child(v, "spec")["persistentVolumeReclaimPolicy"] = "Delete" },
		"rollback-as-data": func(p, _, _ object) {
			child(p, "spec")["volumes"] = []any{object{"name": "v2-data", "persistentVolumeClaim": object{"claimName": "email-data-encrypted", "readOnly": true}}}
		},
		"additional-persistent-store": func(p, _, _ object) {
			spec := child(p, "spec")
			spec["volumes"] = append(spec["volumes"].([]any), object{"name": "legacy-data", "persistentVolumeClaim": object{"claimName": "email-data-encrypted"}})
		},
		"shadowed-serving-path": func(p, _, _ object) {
			server := items(child(p, "spec"), "containers")[0]
			server["volumeMounts"] = append(server["volumeMounts"].([]any), object{"name": "config", "mountPath": "/var/lib/stalwart-v2/data"})
		},
		"read-only-data": func(p, _, _ object) {
			child(items(child(p, "spec"), "volumes")[0], "persistentVolumeClaim")["readOnly"] = true
		},
		"volume-of-another-claim": func(_, _, v object) { child(child(v, "spec"), "claimRef")["name"] = "private-mail-data" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			p, c, v := servingFixture()
			mutate(p, c, v)
			if _, err := proveServingSource(p, c, v, fixtureImage); err == nil {
				t.Fatal("a store other than the encrypted serving claim was accepted")
			}
		})
	}
}

func proxyServingFixture() (object, object, object) {
	p, c, v := servingFixture()
	child(p, "spec")["containers"] = append(child(p, "spec")["containers"].([]any), object{"name": "client-proxy", "image": fixtureImage})
	child(p, "status")["containerStatuses"] = append(child(p, "status")["containerStatuses"].([]any), object{"name": "client-proxy", "imageID": "runtime-proxy", "ready": true, "restartCount": float64(0)})
	return p, c, v
}

func TestReviewedProxyProfilePreservesServingIdentity(t *testing.T) {
	p, c, v := proxyServingFixture()
	original, err := proveServingSource(p, c, v, fixtureImage)
	if err != nil {
		t.Fatal("reviewed proxy profile refused:", err)
	}
	for _, index := range []int{0, 1} {
		container := items(child(p, "spec"), "containers")[index]
		container["image"] = "unreviewed:latest"
		if _, err := proveServingSource(p, c, v, fixtureImage); err == nil {
			t.Fatal("unreviewed serving component accepted")
		}
		container["image"] = fixtureImage
	}
	for _, key := range []string{"containers", "containerStatuses"} {
		parent := child(p, "spec")
		if key == "containerStatuses" {
			parent = child(p, "status")
		}
		values := parent[key].([]any)
		values[0], values[1] = values[1], values[0]
	}
	reordered, err := proveServingSource(p, c, v, fixtureImage)
	if err != nil || reordered != original {
		t.Fatal("API list order changed serving identity")
	}
	for _, key := range []string{"imageID", "restartCount"} {
		status := items(child(p, "status"), "containerStatuses")[0]
		before := status[key]
		if key == "imageID" {
			status[key] = "replaced-runtime"
		} else {
			status[key] = float64(1)
		}
		changed, err := proveServingSource(p, c, v, fixtureImage)
		if err != nil || changed == original {
			t.Fatalf("%s drift was not bound to the source", key)
		}
		status[key] = before
	}
}

func TestUnreviewedOrUnreadyServingProfilesRefuseRecovery(t *testing.T) {
	mutations := map[string]func(object){
		"unknown-container": func(p object) {
			items(child(p, "spec"), "containers")[0]["name"] = "unknown"
			items(child(p, "status"), "containerStatuses")[0]["name"] = "unknown"
		},
		"duplicate-container": func(p object) {
			child(p, "spec")["containers"].([]any)[1] = items(child(p, "spec"), "containers")[0]
		},
		"missing-main": func(p object) {
			child(p, "spec")["containers"] = child(p, "spec")["containers"].([]any)[1:]
			child(p, "status")["containerStatuses"] = child(p, "status")["containerStatuses"].([]any)[1:]
		},
		"duplicate-status": func(p object) {
			child(p, "status")["containerStatuses"].([]any)[1] = items(child(p, "status"), "containerStatuses")[0]
		},
		"missing-status":     func(p object) { delete(child(p, "status"), "containerStatuses") },
		"unknown-status":     func(p object) { items(child(p, "status"), "containerStatuses")[0]["name"] = "unknown" },
		"unready-status":     func(p object) { items(child(p, "status"), "containerStatuses")[0]["ready"] = false },
		"missing-runtime":    func(p object) { delete(items(child(p, "status"), "containerStatuses")[0], "imageID") },
		"negative-restart":   func(p object) { items(child(p, "status"), "containerStatuses")[0]["restartCount"] = float64(-1) },
		"malformed-restart":  func(p object) { items(child(p, "status"), "containerStatuses")[0]["restartCount"] = "0" },
		"fractional-restart": func(p object) { items(child(p, "status"), "containerStatuses")[0]["restartCount"] = 0.5 },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			p, c, v := proxyServingFixture()
			mutate(p)
			if _, err := proveServingSource(p, c, v, fixtureImage); err == nil {
				t.Fatal("unsafe serving profile accepted")
			}
		})
	}
}

// This opt-in evaluates only fixed source reads, without invoking the recovery
// lifecycle or obtaining workflow mutation authority.
func TestServingSourceLiveReadOnly(t *testing.T) {
	contextName := os.Getenv("EMAIL_RECOVERY_READONLY_SOURCE_CONTEXT")
	if contextName == "" {
		t.Skip("requires an explicitly selected existing read-only context")
	}
	t.Chdir("../..")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	d := recoveryDriver{k: kubectl{context: contextName}}
	first, err := d.readSource(ctx)
	if err != nil {
		t.Fatal("live source refused:", err)
	}
	d.source = first
	if err := d.sourceRetained(ctx); err != nil {
		t.Fatal("live source changed:", err)
	}
}
func TestServingSourceIsBoundAcrossPodClaimAndBackend(t *testing.T) {
	pod, pvc, pv := servingFixture()
	source, err := proveServingSource(pod, pvc, pv, fixtureImage)
	if err != nil || source.podUID != "serving-pod-uid" || source.claimUID != "serving-claim-uid" || source.pv != "serving-volume" || source.pvUID != "serving-pv-uid" || source.reclaim != "Retain" {
		t.Fatal("serving source identity was not preserved")
	}
}
func TestSourceReplacementHookOrWrongClaimRefusesBackup(t *testing.T) {
	mutations := map[string]func(object, object, object){
		"claim-ref": func(_, _, v object) { child(child(v, "spec"), "claimRef")["uid"] = "another-claim" },
		"wrong-pod-volume": func(p, _, _ object) {
			child(items(child(p, "spec"), "volumes")[0], "persistentVolumeClaim")["claimName"] = "another-claim"
		},
		"unready":     func(p, _, _ object) { items(child(p, "status"), "conditions")[0]["status"] = "False" },
		"wrong-image": func(p, _, _ object) { items(child(p, "spec"), "containers")[0]["image"] = "unreviewed:latest" },
		"hook": func(p, _, _ object) {
			child(p, "metadata")["annotations"] = object{"pre.hook.backup.velero.io/command": "unsafe-command"}
		},
		"deleting": func(_, c, _ object) { child(c, "metadata")["deletionTimestamp"] = "2026-10-29T10:00:00Z" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			p, c, v := servingFixture()
			mutate(p, c, v)
			if _, err := proveServingSource(p, c, v, fixtureImage); err == nil {
				t.Fatal("unsafe or mismatched source was accepted")
			}
		})
	}
}

func TestLiveSourceMustMatchTheReviewedRuntimeImage(t *testing.T) {
	pod, pvc, pv := servingFixture()
	if _, err := proveServingSource(pod, pvc, pv, ""); err == nil {
		t.Fatal("a missing deployment image fact was accepted")
	}
	if _, err := proveServingSource(pod, pvc, pv, "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:2222222222222222222222222222222222222222222222222222222222222222"); err == nil {
		t.Fatal("a live image different from the reviewed declaration was accepted")
	}
}

// v1ServingFixture is the Pod that serves the migrated store, and still holds the claim
// it came from for the containers that run before the server.
func v1ServingFixture() (object, object, object) {
	pod, pvc, pv := servingFixture()
	spec := child(pod, "spec")
	spec["containers"] = []any{object{"name": "private-mail", "image": fixtureV1Image, "volumeMounts": []any{
		object{"name": "datastore", "mountPath": "/etc/stalwart/config.json"}, object{"name": "data-1x", "mountPath": "/var/lib/stalwart"}}}}
	spec["volumes"] = []any{object{"name": "data-1x", "persistentVolumeClaim": object{"claimName": "email-data-encrypted-1x"}},
		object{"name": "v2-data", "persistentVolumeClaim": object{"claimName": "email-data-encrypted-v2"}}, object{"name": "tmp", "emptyDir": object{}}}
	child(pvc, "metadata")["name"] = "email-data-encrypted-1x"
	child(child(child(pvc, "spec"), "resources"), "requests")["storage"] = "4Gi"
	child(child(pv, "spec"), "claimRef")["name"] = "email-data-encrypted-1x"
	return pod, pvc, pv
}

func TestTheMigratedClaimIsTheServingSourceOfA1xImage(t *testing.T) {
	pod, pvc, pv := v1ServingFixture()
	source, err := proveServingSource(pod, pvc, pv, fixtureV1Image)
	if err != nil || source.volume != "data-1x" || source.claimSize != "4Gi" {
		t.Fatal("the migrated serving store was refused:", err)
	}
	spec := child(pod, "spec")
	spec["volumes"] = append(spec["volumes"].([]any)[:1:1], spec["volumes"].([]any)[2])
	if _, err := proveServingSource(pod, pvc, pv, fixtureV1Image); err != nil {
		t.Fatal("the store was refused without the claim it came from:", err)
	}
	volume := func(p object, n int) object { return items(child(p, "spec"), "volumes")[n] }
	for name, mutate := range map[string]func(object, object, object){
		"an unencrypted claim":      func(_, c, _ object) { child(c, "spec")["storageClassName"] = "longhorn-wffc" },
		"the size of the old claim": func(_, c, _ object) { child(child(child(c, "spec"), "resources"), "requests")["storage"] = "2Gi" },
		"a third claim": func(p, _, _ object) {
			volume(p, 2)["persistentVolumeClaim"] = object{"claimName": "email-data-encrypted"}
		},
		"another claim beside it": func(p, _, _ object) {
			child(volume(p, 1), "persistentVolumeClaim")["claimName"] = "email-data-encrypted"
		},
		"the old claim twice": func(p, _, _ object) { child(p, "spec")["volumes"].([]any)[2] = volume(p, 1) },
		"the old claim as the store": func(p, _, _ object) {
			child(volume(p, 0), "persistentVolumeClaim")["claimName"] = "email-data-encrypted-v2"
		},
		"only the old claim":            func(p, _, _ object) { child(p, "spec")["volumes"] = []any{volume(p, 1)} },
		"the old claim in the server":   func(p, _, _ object) { mountIn(p, object{"name": "v2-data", "mountPath": "/old"}) },
		"a volume over the store":       func(p, _, _ object) { mountIn(p, object{"name": "tmp", "mountPath": "/var/lib/stalwart/data"}) },
		"a volume above the store":      func(p, _, _ object) { mountIn(p, object{"name": "tmp", "mountPath": "/var/lib"}) },
		"the volume of the old claim":   func(_, _, v object) { child(child(v, "spec"), "claimRef")["name"] = "email-data-encrypted-v2" },
		"an image of the other version": func(p, _, _ object) { items(child(p, "spec"), "containers")[0]["image"] = fixtureImage },
	} {
		p, c, v := v1ServingFixture()
		mutate(p, c, v)
		if _, err := proveServingSource(p, c, v, fixtureV1Image); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	p, c, v := v1ServingFixture()
	items(child(p, "spec"), "containers")[0]["image"] = fixtureImage
	if _, err := proveServingSource(p, c, v, fixtureImage); err == nil {
		t.Error("the 0.16 image was accepted on the migrated store")
	}
	p, c, v = servingFixture()
	items(child(p, "spec"), "containers")[0]["image"] = fixtureV1Image
	if _, err := proveServingSource(p, c, v, fixtureV1Image); err == nil {
		t.Error("the 1.x image was accepted on the old store")
	}
}

func mountIn(p, mount object) {
	server := items(child(p, "spec"), "containers")[0]
	server["volumeMounts"] = append(server["volumeMounts"].([]any), mount)
}

func TestTheCopyGetsTheRoomOfItsClaim(t *testing.T) {
	claims := 0
	for _, resource := range recoveryResources(rehearsalInvocation(t), "k", "a") {
		sizeCopy(resource, "4Gi")
		if resource["kind"] == "PersistentVolumeClaim" {
			claims++
			if child(child(child(resource, "spec"), "resources"), "requests")["storage"] != "4Gi" {
				t.Fatal("the copy keeps another size")
			}
		}
	}
	if claims != 1 {
		t.Fatal("the copy has no claim of its own")
	}
}

// The Pod that each overlay renders, not a fixture of one, is the serving source.
func TestTheRenderedPodsAreTheServingSource(t *testing.T) {
	for overlay, image := range map[string]string{"stalwart/server": fixtureImage, "stalwart": fixtureV1Image} {
		output, err := exec.CommandContext(t.Context(), "kubectl", "kustomize", "../../k8s/providers/hetzner/infrastructure/"+overlay).Output()
		if err != nil {
			t.Fatal(err)
		}
		spec := object{}
		for decoder := yaml.NewDecoder(bytes.NewReader(output)); ; {
			var o object
			if decoder.Decode(&o) != nil {
				break
			}
			if o["kind"] == "StatefulSet" {
				data, err := json.Marshal(child(child(child(o, "spec"), "template"), "spec"))
				if err != nil || json.Unmarshal(data, &spec) != nil {
					t.Fatal("the rendered Pod cannot be read")
				}
			}
		}
		pod, pvc, pv := proxyServingFixture()
		if image == fixtureV1Image {
			_, pvc, pv = v1ServingFixture()
		}
		for _, container := range items(spec, "containers") {
			container["image"] = image
		}
		pod["spec"] = spec
		if _, err := proveServingSource(pod, pvc, pv, image); err != nil {
			t.Errorf("%s: %v", overlay, err)
		}
		other := fixtureV1Image
		if image == other {
			other = fixtureImage
		}
		for _, container := range items(spec, "containers") {
			container["image"] = other
		}
		if _, err := proveServingSource(pod, pvc, pv, other); err == nil {
			t.Errorf("%s was accepted with the other server's image", overlay)
		}
	}
}
