package main

import (
	"reflect"
	"testing"

	"github.com/google/cel-go/cel"
)

func TestKubescapeReplayAdmissionProtectsTheWitnessAndArchive(t *testing.T) {
	archived, backup, helper, verifier, samples := kubescapeReplayAssetsFixture()
	assets, err := makeKubescapeReplayAssets(kubescapeReplayTestRun, archived, backup, helper, verifier, kubescapeReplayTestExecutor, samples)
	if err != nil {
		t.Fatal(err)
	}
	scope := kubescapeReplayPrefix + kubescapeReplayTestRun
	witness := text(assets.Witness, "metadata", "name")
	if text(assets.Policy, "spec", "failurePolicy") != "Fail" ||
		text(assets.Binding, "spec", "policyName") != scope ||
		!reflect.DeepEqual(value(assets.Binding, "spec", "validationActions"), []any{"Deny"}) ||
		text(value(assets.Policy, "spec", "matchConditions").([]any)[0].(object), "expression") != `request.namespace == "`+scope+`"` {
		t.Fatal("request denial is not confined to the run's replay namespace")
	}
	rule := value(assets.Policy, "spec", "matchConstraints", "resourceRules").([]any)[0].(object)
	if !reflect.DeepEqual(value(rule, "resources"), []any{"pods", "pods/ephemeralcontainers"}) ||
		!reflect.DeepEqual(value(rule, "operations"), []any{"CREATE", "UPDATE"}) {
		t.Fatal("the fence does not cover Pod changes")
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	var programs []cel.Program
	for _, entry := range value(assets.Policy, "spec", "validations").([]any) {
		ast, issues := env.Compile(text(entry.(object), "expression"))
		if issues != nil && issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		programs = append(programs, program)
	}

	for _, test := range []struct {
		name, actor, verb string
		dryRun, allowed   bool
		alter             func(object)
	}{
		{name: "exact archive by Velero", actor: openBaoAuditVeleroActor, allowed: true},
		{name: "server validation by executor", actor: kubescapeReplayTestExecutor, dryRun: true, allowed: true},
		{name: "executor cannot start a real replay", actor: kubescapeReplayTestExecutor},
		{name: "arbitrary identity cannot validate", actor: "different-actor", dryRun: true},
		{name: "no update after admission", actor: openBaoAuditVeleroActor, verb: "UPDATE"},
		{name: "restore must match the selected archive", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			valueObject(pod, "metadata", "labels")["velero.io/backup-name"] = "different-backup"
		}},
		{name: "no inherited restore hooks", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			valueObject(pod, "metadata")["annotations"] = object{"post.hook.restore.velero.io/command": "fixture"}
		}},
		{name: "original serving claim cannot be mounted", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			volume := value(pod, "spec", "volumes").([]any)[0].(object)
			valueObject(volume, "persistentVolumeClaim")["claimName"] = "kubescape-storage-v2"
		}},
		{name: "verification mount must remain read only", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			container := value(pod, "spec", "containers").([]any)[0].(object)
			value(container, "volumeMounts").([]any)[0].(object)["readOnly"] = false
		}},
		{name: "immutable witness cannot be replaced", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			volume := value(pod, "spec", "volumes").([]any)[1].(object)
			valueObject(volume, "configMap")["name"] = "unbound-input"
		}},
		{name: "no credential or sidecar", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			container := value(pod, "spec", "containers").([]any)[0].(object)
			container["envFrom"] = []any{object{"secretRef": object{"name": "unbound-input"}}}
		}},
		{name: "temporary storage remains bounded", actor: openBaoAuditVeleroActor, alter: func(pod object) {
			volume := value(pod, "spec", "volumes").([]any)[2].(object)
			valueObject(volume, "emptyDir")["sizeLimit"] = "5Gi"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := kubescapeReplayPodSpec(helper, verifier, witness)
			spec["serviceAccountName"] = "default"
			value(spec, "initContainers").([]any)[0].(object)["args"] = []any{
				"0171a201-a2ad-4447-8cb6-9aaacdb186be",
			}
			pod := object{"spec": spec, "metadata": object{"name": archived.Name, "labels": object{
				kubescapeReplayOwner: kubescapeReplayTestRun, "velero.io/exclude-from-backup": "true",
				"velero.io/backup-name": backup.Parent.Name, "velero.io/restore-name": scope,
			}}}
			if test.alter != nil {
				test.alter(pod)
			}
			verb := test.verb
			if verb == "" {
				verb = "CREATE"
			}
			request := object{"userInfo": object{"username": test.actor}, "dryRun": test.dryRun, "operation": verb}
			accepted := true
			for i, program := range programs {
				out, _, err := program.Eval(object{"object": pod, "request": request})
				if err != nil || out.Value() != true {
					accepted = false
					if test.allowed {
						t.Errorf("the qualified Pod failed expression %d: %v", i, err)
					}
				}
			}
			if accepted != test.allowed {
				t.Fatalf("admitted = %t, want %t", accepted, test.allowed)
			}
		})
	}
}
