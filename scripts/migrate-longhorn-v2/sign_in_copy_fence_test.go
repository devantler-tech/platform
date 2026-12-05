package main

import (
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
)

func TestSignInCopyMatchesProductionContainerSecurityDefaults(t *testing.T) {
	const run = "47091094809"
	const source = "56e3eb27df4e08de4f8af5bad722c0fe73027f21"
	makePod := func() object { return signInCopyPod(run, source, "prod-worker-2", "fixture") }
	desired, admitted := makePod(), makePod()
	container := value(admitted, "spec", "containers").([]any)[0].(object)
	security := valueObject(container, "securityContext")
	security["seLinuxOptions"] = object{}
	if field := storageCopyVolumePodShapeMismatch(admitted, desired, signInCopyNamespace, signInCopyOwner); field != "" {
		t.Fatalf("the production SELinux baseline changed the exact Pod: %s", field)
	}
	security["seLinuxOptions"] = object{"type": "another_t"}
	if field := storageCopyVolumePodShapeMismatch(admitted, desired, signInCopyNamespace, signInCopyOwner); field != "spec.containers.securityContext" {
		t.Fatalf("changed SELinux isolation must be refused, got %q", field)
	}
}

func TestSignInCopyFenceOnlyAcceptsOwnedReadonlyCopy(t *testing.T) {
	const run = "12345"
	const executor = "migration-writer"
	source := strings.Repeat("a", 40)
	policy := signInCopyFence(run, source, executor)
	validations := value(policy, "spec", "validations").([]any)
	validation := text(validations[0].(object), "expression")
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	ast, issues := env.Compile(validation)
	if issues.Err() != nil {
		t.Fatal(issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, actor string
		change      func(object)
		allowed     bool
	}{
		{name: "owned copy pod", actor: executor, allowed: true},
		{name: "ordinary pod", actor: "controller", allowed: true, change: func(pod object) {
			valueObject(pod, "metadata")["name"] = "unrelated-pod"
			delete(valueObject(pod, "spec"), "volumes")
		}},
		{name: "copy by other identity", actor: "other-writer"},
		{name: "wrong owner", actor: executor, change: func(pod object) {
			valueObject(pod, "metadata", "annotations")[signInCopyOwner] = "foreign"
		}},
		{name: "reserved name without mounts", actor: executor, change: func(pod object) {
			delete(valueObject(pod, "spec"), "volumes")
		}},
		{name: "writable source", actor: executor, change: func(pod object) {
			original := value(pod, "spec", "volumes").([]any)[0].(object)
			delete(valueObject(original, "persistentVolumeClaim"), "readOnly")
		}},
		{name: "workload claims mounted by normal controller", actor: "controller", change: func(pod object) {
			valueObject(pod, "metadata")["name"] = "codex-engineer"
			valueObject(pod, "spec")["volumes"] = signInMountFixture(signInCopyTarget)
		}},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			pod := signInCopyPod(run, source, "prod-worker-1", "1")
			if trial.change != nil {
				trial.change(pod)
			}
			result, _, err := program.Eval(object{
				"object": pod, "request": object{"userInfo": object{"username": trial.actor}},
			})
			if err != nil || result.Value() != trial.allowed {
				t.Fatalf("admission result = %v, error = %v, want %v", result, err, trial.allowed)
			}
		})
	}
}

func TestSignInCopyFenceKeepsTheOriginalUnavailableAfterVerification(t *testing.T) {
	source := strings.Repeat("a", 40)
	hold := signInSourceHoldFence(signInCopyFence("12345", source, "migration-writer"))
	checks := value(hold, "spec", "validations").([]any)
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	ast, issues := env.Compile(text(checks[0].(object), "expression"))
	if issues.Err() != nil {
		t.Fatal(issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	for _, claim := range []string{signInCopyOriginal, signInCopyTarget} {
		result, _, err := program.Eval(object{
			"object": object{"spec": object{"volumes": signInMountFixture(claim)}},
		})
		if err != nil || result.Value() != (claim == signInCopyTarget) {
			t.Fatalf("admission for %q = %v, error = %v", claim, result, err)
		}
	}
}
