package main

import (
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
)

func TestRustFSReplayFenceSeparatesVeleroFromTheIsolatedReader(t *testing.T) {
	const run = "12345678901"
	const executor = "maintenance-executor"
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	scope := rustFSReplayFixtureScope()
	policy, binding, err := rustFSReplayFence(run, scope, helper, executor)
	if err != nil {
		t.Fatal(err)
	}
	namespace := rustFSReplayNamespacePrefix + run
	if text(policy, "spec", "failurePolicy") != "Fail" ||
		text(binding, "spec", "policyName") != namespace ||
		value(binding, "spec", "validationActions").([]any)[0] != "Deny" ||
		text(value(policy, "spec", "matchConditions").([]any)[0].(object), "expression") != `request.namespace == "`+namespace+`"` {
		t.Fatal("the admission policy is not a fail-closed fence for the isolated namespace")
	}

	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	var programs []cel.Program
	for _, entry := range value(policy, "spec", "validations").([]any) {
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
	for _, tt := range []struct {
		name, user string
		reader     bool
		mutate     func(object)
		want       bool
	}{
		{name: "modified restore by Velero", user: openBaoAuditVeleroActor, want: true},
		{name: "loopback RustFS by the protected executor", user: executor, reader: true, want: true},
		{name: "executor cannot impersonate the transfer", user: executor},
		{name: "Velero cannot run the reader", user: openBaoAuditVeleroActor, reader: true},
		{name: "foreign helper", user: openBaoAuditVeleroActor, mutate: func(pod object) {
			value(pod, "spec", "initContainers").([]any)[0].(object)["image"] = "foreign.example/image"
		}},
		{name: "wrong restore UID format", user: openBaoAuditVeleroActor, mutate: func(pod object) {
			value(pod, "spec", "initContainers").([]any)[0].(object)["args"] = []any{"unbound"}
		}},
		{name: "archived restore hook", user: openBaoAuditVeleroActor, mutate: func(pod object) {
			valueObject(pod, "metadata")["annotations"] = object{"post.hook.restore.velero.io/command": `["fixture"]`}
		}},
		{name: "archived claim", user: openBaoAuditVeleroActor, mutate: func(pod object) {
			mount := value(pod, "spec", "volumes").([]any)[0].(object)
			valueObject(mount, "persistentVolumeClaim")["claimName"] = rustFSClaim
		}},
		{name: "archived credential", user: executor, reader: true, mutate: func(pod object) {
			container := value(pod, "spec", "containers").([]any)[0].(object)
			env := value(container, "env").([]any)[4].(object)
			valueObject(env, "valueFrom", "secretKeyRef")["name"] = rustFSAteletSecret
		}},
		{name: "service exposure", user: executor, reader: true, mutate: func(pod object) {
			container := value(pod, "spec", "containers").([]any)[0].(object)
			value(container, "env").([]any)[0].(object)["value"] = ":9000"
		}},
		{name: "foreign sidecar", user: executor, reader: true, mutate: func(pod object) {
			spec := valueObject(pod, "spec")
			spec["initContainers"] = []any{object{"name": "sidecar"}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := rustFSReplayApplication(run)
			if !tt.reader {
				meta := valueObject(pod, "metadata")
				meta["name"] = scope.Pod.Name
				labels := valueObject(meta, "labels")
				labels["velero.io/backup-name"], labels["velero.io/restore-name"] = scope.Backup.Parent.Name, namespace
				spec := rustFSReplayRestorePodSpec(helper)
				value(spec, "initContainers").([]any)[0].(object)["args"] = []any{rustFSFixtureUID(52)}
				pod["spec"] = spec
			}
			valueObject(pod, "spec")["serviceAccountName"] = "default"
			if tt.mutate != nil {
				tt.mutate(pod)
			}
			admitted := true
			for i, program := range programs {
				out, _, err := program.Eval(object{"object": pod,
					"request": object{"operation": "CREATE", "userInfo": object{"username": tt.user}}})
				if err != nil || out.Value() != true {
					admitted = false
					if tt.want {
						t.Errorf("policy rejected the scoped Pod at expression %d: %v", i, err)
					}
				}
			}
			if admitted != tt.want {
				t.Fatalf("admitted = %t, want %t", admitted, tt.want)
			}
		})
	}
}
