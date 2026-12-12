package main

import (
	"strings"
	"testing"

	"cel.dev/cel-go/cel"
)

func TestElasticPlacementFencesClosePodAndLonghornPlacements(t *testing.T) {
	target := elasticEvacuationFixture().Target
	pairs, err := elasticPlacementFences(target)
	if err != nil || len(pairs) != 3 {
		t.Fatalf("the final placement fences could not be constructed: %v", err)
	}
	routes := [][]any{{"pods"}, {"pods/binding", "bindings"}, {"replicas", "engines", "enginefrontends", "shards", "shardgroups"}}
	destinations := []string{"object.spec.?nodeName.orValue('')", "object.target.name", "object.spec.?nodeID.orValue('')"}
	for i, pair := range pairs {
		policy, binding := pair.Policy, pair.Binding
		if text(policy, "kind") != "ValidatingAdmissionPolicy" || text(binding, "kind") != "ValidatingAdmissionPolicyBinding" ||
			text(policy, "spec", "failurePolicy") != "Fail" ||
			text(binding, "spec", "policyName") != text(policy, "metadata", "name") ||
			text(policy, "metadata", "annotations", elasticEvacuationOwner) != target.Ownership ||
			text(binding, "metadata", "annotations", elasticEvacuationOwner) != target.Ownership {
			t.Fatal("the policy and binding must be an exact fail-closed owned pair")
		}
		deny, ok := value(binding, "spec", "validationActions").([]any)
		constraints, matchOK := value(policy, "spec", "matchConstraints", "resourceRules").([]any)
		if !ok || len(deny) != 1 || deny[0] != "Deny" || !matchOK || len(constraints) != 1 {
			t.Fatal("a fence is inactive or unexpectedly broad")
		}
		resources, _ := value(constraints[0].(object), "resources").([]any)
		if len(resources) != len(routes[i]) {
			t.Fatal("a placement path is missing or widened")
		}
		for j := range resources {
			if resources[j] != routes[i][j] {
				t.Fatal("the policy does not cover this placement path")
			}
		}
		validator := value(policy, "spec", "validations").([]any)[0].(object)
		if text(validator, "expression") != destinations[i]+" != '"+target.Node+"'" {
			t.Fatal("admission must refuse only the retiring destination")
		}
	}
	rule := value(pairs[2].Policy, "spec", "matchConstraints", "resourceRules").([]any)[0].(object)
	operations := value(rule, "operations").([]any)
	conditions := value(pairs[2].Policy, "spec", "matchConditions").([]any)
	if len(operations) != 2 || operations[0] != "CREATE" || operations[1] != "UPDATE" ||
		len(conditions) != 1 || text(conditions[0].(object), "expression") != "request.namespace == 'longhorn-system'" {
		t.Fatal("the Longhorn fence must stop placement during creation and relocation in its own namespace")
	}
	target.Ownership = "replacement-owner"
	replacement, err := elasticPlacementFences(target)
	if err != nil || text(replacement[0].Policy, "metadata", "name") == text(pairs[0].Policy, "metadata", "name") {
		t.Fatal("a new evacuation must have independent admission objects")
	}
}

func TestElasticPlacementFenceRejectsUnownedAndInvalidNodeIdentity(t *testing.T) {
	for _, name := range []string{"prod-worker-1", "autoscale-longhorn-v1-1", "autoscale-cx43-a' || true", strings.Repeat("x", 250)} {
		target := elasticEvacuationFixture().Target
		target.Node = name
		if _, err := elasticPlacementFences(target); err == nil {
			t.Fatal("unqualified target selected for admission enforcement")
		}
	}
	target := elasticEvacuationFixture().Target
	target.Ownership = ""
	if _, err := elasticPlacementFences(target); err == nil {
		t.Fatal("ownership-free enforcement is out of scope")
	}
}

func TestElasticPlacementFenceCELRefusesOnlyTheRetiringDestination(t *testing.T) {
	target := elasticEvacuationFixture().Target
	pairs, err := elasticPlacementFences(target)
	if err != nil {
		t.Fatal(err)
	}
	env, err := cel.NewEnv(cel.OptionalTypes(), cel.Variable("object", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	for index, test := range []struct {
		allowed []object
		denied  object
	}{
		{
			allowed: []object{{"spec": object{}}, {"spec": object{"nodeName": "other-node"}}},
			denied:  object{"spec": object{"nodeName": target.Node}},
		},
		{
			allowed: []object{{"target": object{"name": "other-node"}}},
			denied:  object{"target": object{"name": target.Node}},
		},
		{
			allowed: []object{{"spec": object{}}, {"spec": object{"nodeID": "other-node"}}},
			denied:  object{"spec": object{"nodeID": target.Node}},
		},
	} {
		validation := value(pairs[index].Policy, "spec", "validations").([]any)[0].(object)
		ast, problems := env.Compile(text(validation, "expression"))
		if err := problems.Err(); err != nil {
			t.Fatal(err)
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		for _, admission := range append([]object{test.denied}, test.allowed...) {
			got, _, err := program.Eval(map[string]any{"object": admission})
			expected := text(admission, "spec", "nodeName") != target.Node && text(admission, "target", "name") != target.Node &&
				text(admission, "spec", "nodeID") != target.Node
			if err != nil || got.Value() != expected {
				t.Fatalf("placement decision mismatch: expected %t, got %v (%v)", expected, got, err)
			}
		}
	}
}
