package main

import "testing"

func TestCorootApplicationTemplateChangesOnlyTheImmutableClaimTemplate(t *testing.T) {
	ns := corootApplicationNamespace
	cr := rustFSObject("coroot.com/v1", "Coroot", ns, "coroot", 131,
		object{"storage": object{"className": "longhorn-v2", "size": corootApplicationVolumeSize}}, nil)
	set := rustFSObject("apps/v1", "StatefulSet", ns, corootApplication, 132, object{
		"replicas": float64(2), "podManagementPolicy": "OrderedReady",
		"persistentVolumeClaimRetentionPolicy": object{"whenDeleted": "Retain", "whenScaled": "Retain"},
		"template":                             object{"spec": object{"containers": []any{object{"name": "coroot", "image": corootApplicationImageID}}}},
		"volumeClaimTemplates": []any{object{
			"metadata": object{"name": "data"},
			"spec": object{"storageClassName": "hcloud", "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
				"resources": object{"requests": object{"storage": "2Gi"}}},
		}},
	}, object{"observedGeneration": float64(1), "readyReplicas": float64(2), "currentRevision": "coroot-stable", "updateRevision": "coroot-stable"})
	valueObject(set, "metadata")["ownerReferences"] = []any{object{
		"apiVersion": "coroot.com/v1", "kind": "Coroot", "name": "coroot", "uid": benchmarkIdentity(cr).UID, "controller": true,
	}}
	want, class, err := corootApplicationV2TemplateSpec(cr, set)
	if err != nil || class != "hcloud" {
		t.Fatalf("the exact provider template was refused: %v", err)
	}
	spec := valueObject(value(set, "spec", "volumeClaimTemplates").([]any)[0].(object), "spec")
	desired := valueObject(value(want, "volumeClaimTemplates").([]any)[0].(object), "spec")
	if text(spec, "storageClassName") != "hcloud" || text(spec, "resources", "requests", "storage") != "2Gi" ||
		text(desired, "storageClassName") != "longhorn-v2" || text(desired, "resources", "requests", "storage") != "10Gi" {
		t.Fatal("the generated template changed live state or lost the qualified claim size")
	}
	desired["storageClassName"] = "hcloud"
	valueObject(desired, "resources", "requests")["storage"] = "2Gi"
	if before, _ := keeperTemplateSHA(value(set, "spec")); before == "" {
		t.Fatal("original spec could not be sealed")
	} else if after, _ := keeperTemplateSHA(want); after != before {
		t.Fatal("the target spec also changed a field outside the claim template")
	}
	valueObject(spec, "resources", "requests")["storage"] = "3Gi"
	if _, _, err := corootApplicationV2TemplateSpec(cr, set); err == nil {
		t.Fatal("an unrelated source capacity was treated as the qualified template")
	}
}

func TestCorootApplicationTemplateHandbackRejectsReplacedProcess(t *testing.T) {
	controller := benchmarkResource{Name: corootApplication, Namespace: corootApplicationNamespace, UID: rustFSFixtureUID(133)}
	before := corootApplicationTemplateWitness{Class: "hcloud", Controller: controller, TargetSHA: "reviewed-target"}
	before.Members[0].Process.Container = "original-process"
	after := before
	after.Class, after.SpecSHA, after.Controller.UID = "longhorn-v2", before.TargetSHA, rustFSFixtureUID(134)
	if !corootApplicationTemplateAdopted(before, after) {
		t.Fatal("the same serving processes were refused after controller adoption")
	}
	after.Members[0].Process.Container = "another-process"
	if corootApplicationTemplateAdopted(before, after) {
		t.Fatal("controller adoption was accepted despite a restarted workload")
	}
}
