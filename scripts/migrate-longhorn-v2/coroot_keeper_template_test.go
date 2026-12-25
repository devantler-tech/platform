package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestKeeperTemplateAdoptionPreservesTheExistingWorkloadSpec(t *testing.T) {
	tests := map[string]func(object, object){
		"verified migrated class": nil,
		"provider class still declared": func(cr, _ object) {
			valueObject(cr, "spec", "clickhouse", "keeper", "storage")["className"] = "hcloud"
		},
		"declared size changed": func(cr, _ object) {
			valueObject(cr, "spec", "clickhouse", "keeper", "storage")["size"] = "10Gi"
		},
		"foreign controller owner": func(_ object, set object) {
			refs := value(set, "metadata", "ownerReferences").([]any)
			refs[0].(object)["uid"] = "90000000-1000-4000-8000-000000000003"
		},
		"claim cascade is enabled": func(_ object, set object) {
			valueObject(set, "spec", "persistentVolumeClaimRetentionPolicy")["whenDeleted"] = "Delete"
		},
		"noncanonical volume template": func(_ object, set object) {
			templates := value(set, "spec", "volumeClaimTemplates").([]any)
			valueObject(templates[0].(object), "metadata")["name"] = "other"
		},
		"template contains a different class": func(_ object, set object) {
			templates := value(set, "spec", "volumeClaimTemplates").([]any)
			valueObject(templates[0].(object), "spec")["storageClassName"] = "longhorn-wffc"
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			cr, set := keeperTemplateFixture()
			if change != nil {
				change(cr, set)
			}
			spec, err := keeperV2TemplateSpec(cr, set)
			if change != nil {
				if err == nil {
					t.Fatal("the unverified template was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := valueObject(set, "spec")
			before := valueObject(want["volumeClaimTemplates"].([]any)[0].(object), "spec")
			if before["storageClassName"] != "hcloud" {
				t.Fatal("the input template changed")
			}
			before["storageClassName"] = "longhorn-v2"
			if !reflect.DeepEqual(spec, want) {
				t.Fatal("adoption would change a field outside the claim's class")
			}
		})
	}
}

func keeperTemplateFixture() (object, object) {
	const owner = "10000000-1000-4000-8000-000000000001"
	cr := object{"apiVersion": "coroot.com/v1", "kind": "Coroot", "metadata": object{
		"name": "coroot", "namespace": corootKeeperNamespace, "uid": owner, "resourceVersion": "31",
	}, "spec": object{"clickhouse": object{"keeper": object{"storage": object{"className": "longhorn-v2", "size": "2Gi"}}}}}
	set := object{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": object{
		"name": corootKeeperName, "namespace": corootKeeperNamespace, "resourceVersion": "34",
		"uid": "10000000-1000-4000-8000-000000000002",
		"ownerReferences": []any{object{"apiVersion": "coroot.com/v1", "kind": "Coroot",
			"name": "coroot", "uid": owner, "controller": true}},
	}, "spec": object{
		"replicas": float64(3), "serviceName": "coroot-clickhouse-keeper-headless",
		"persistentVolumeClaimRetentionPolicy": object{"whenDeleted": "Retain", "whenScaled": "Retain"},
		"selector":                             object{"matchLabels": corootKeeperSelector()},
		"template":                             object{"spec": object{"containers": []any{object{"name": "clickhouse-keeper", "image": corootKeeperImage}}}},
		"volumeClaimTemplates": []any{object{"metadata": object{"name": "data"}, "spec": object{
			"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "storageClassName": "hcloud",
			"resources": object{"requests": object{"storage": "2Gi"}},
		}}},
	}}
	return cr, set
}

func TestKeeperTemplateAdoptionReusesTheExactServingCohort(t *testing.T) {
	before := keeperTemplateWitness{
		Controller: benchmarkResource{Name: corootKeeperName, UID: "old-controller"},
		Coroot:     benchmarkResource{Name: "coroot", UID: "coroot"},
		Budget:     benchmarkResource{Name: corootKeeperName, UID: "pdb"},
		Class:      "hcloud", SpecSHA256: "old-hash", TargetSHA256: "expected-hash",
		Members: [3]corootKeeperMember{
			{Pod: "keeper-0", UID: "old-0", ContainerID: "original-0"},
			{Pod: "keeper-1", UID: "old-1", ContainerID: "original-1"},
			{Pod: "keeper-2", UID: "old-2", ContainerID: "original-2"},
		},
		Claims: [3]benchmarkResource{{Name: "claim-0", UID: "vol-0"}, {Name: "claim-1", UID: "vol-1"}, {Name: "claim-2", UID: "vol-2"}},
	}
	for name, drift := range map[string]func(*keeperTemplateWitness){
		"same processes and volumes adopted": nil,
		"old controller still applies":       func(w *keeperTemplateWitness) { w.Controller = before.Controller },
		"provider default still applies":     func(w *keeperTemplateWitness) { w.Class = "hcloud" },
		"other new template change":          func(w *keeperTemplateWitness) { w.SpecSHA256 = "unreviewed-change" },
		"member restarted":                   func(w *keeperTemplateWitness) { w.Members[1].ContainerID = "retry-1" },
		"controller revision changed":        func(w *keeperTemplateWitness) { w.Revision = "other" },
		"operator spec changed":              func(w *keeperTemplateWitness) { w.CorootSpecSHA256 = "other" },
		"claim changed":                      func(w *keeperTemplateWitness) { w.Claims[2].UID = "replacement" },
		"budget replaced":                    func(w *keeperTemplateWitness) { w.Budget.UID = "replacement" },
		"Coroot replaced":                    func(w *keeperTemplateWitness) { w.Coroot.UID = "replacement" },
	} {
		t.Run(name, func(t *testing.T) {
			after := before
			after.Class, after.SpecSHA256, after.Controller.UID = "longhorn-v2", before.TargetSHA256, "new-controller"
			if drift != nil {
				drift(&after)
			}
			if keeperTemplateAdopted(before, after) != (drift == nil) {
				t.Fatal("keeper adoption must preserve the exact claims, quorum members and operator identity")
			}
		})
	}
}

func TestKeeperTemplateAdoptionRequiresAnExactFirstMainConfirmation(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, operation, confirmation string
		override                      map[string]string
		want                          bool
	}{
		{name: "read-only scope", operation: observeKeeperTemplateOperation, confirmation: observeKeeperTemplateOperation, want: true},
		{name: "typed exact scope", operation: adoptKeeperTemplateOperation, confirmation: adoptKeeperTemplateOperation + ":" + digest, want: true},
		{name: "observer cannot write", operation: adoptKeeperTemplateOperation, confirmation: observeKeeperTemplateOperation},
		{name: "writer confirmation cannot change scope", operation: observeKeeperTemplateOperation, confirmation: adoptKeeperTemplateOperation + ":" + digest},
		{name: "no name-only deletion", operation: adoptKeeperTemplateOperation, confirmation: adoptKeeperTemplateOperation},
		{name: "no unrelated target", operation: adoptKeeperTemplateOperation, confirmation: adoptKeeperTemplateOperation + ":" + digest, override: map[string]string{"LONGHORN_V2_DATABASE": "some-other-app"}},
		{name: "no other workflow", operation: adoptKeeperTemplateOperation, confirmation: adoptKeeperTemplateOperation + ":" + digest, override: map[string]string{"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/ci.yaml@refs/heads/main"}},
		{name: "no replay", operation: adoptKeeperTemplateOperation, confirmation: adoptKeeperTemplateOperation + ":" + digest, override: map[string]string{"GITHUB_RUN_ATTEMPT": "2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"LONGHORN_V2_OPERATION": tt.operation, "LONGHORN_V2_CONFIRM": tt.confirmation,
				"GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1",
				"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "devantler-tech/platform", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("b", 40), "GITHUB_RUN_ID": "12345678901",
			}
			for key, val := range tt.override {
				env[key] = val
			}
			got, err := authorizeKeeperTemplate(func(key string) string { return env[key] }, tt.operation)
			if (err == nil) != tt.want || tt.want && tt.operation == adoptKeeperTemplateOperation && got != digest {
				t.Fatalf("unexpected scope admission, got digest=%q, err=%v", got, err)
			}
		})
	}
}
