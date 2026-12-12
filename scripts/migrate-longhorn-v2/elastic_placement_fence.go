package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
)

type elasticPlacementFence struct {
	Policy, Binding object
}

type elasticPlacementFenceReadback struct {
	Policy, Binding               benchmarkResource
	PolicyVersion, BindingVersion string
}

var errElasticPlacementFence = errors.New("the owned elastic placement admission is missing, inactive or changed")

func readElasticPlacementFences(ctx context.Context, c client, target elasticEvacuationTarget) ([]elasticPlacementFenceReadback, error) {
	return readElasticPlacementFenceSet(ctx, c, target, true)
}

func readElasticPlacementFenceSet(ctx context.Context, c client, target elasticEvacuationTarget, includeStorage bool) ([]elasticPlacementFenceReadback, error) {
	expected, err := elasticPlacementFences(target)
	if err != nil {
		return nil, err
	}
	var result []elasticPlacementFenceReadback
	for _, pair := range expected {
		name := text(pair.Policy, "metadata", "name")
		if !includeStorage && strings.HasSuffix(name, "-storage") {
			continue
		}
		policy, err := c.get(ctx, "validatingadmissionpolicy", "", name, false)
		if err != nil || !matchesElasticPlacementAdmission(policy, pair.Policy, target.Ownership) {
			return nil, errElasticPlacementFence
		}
		binding, err := c.get(ctx, "validatingadmissionpolicybinding", "", name, false)
		if err != nil || !matchesElasticPlacementAdmission(binding, pair.Binding, target.Ownership) {
			return nil, errElasticPlacementFence
		}
		result = append(result, elasticPlacementFenceReadback{
			Policy: benchmarkIdentity(policy), Binding: benchmarkIdentity(binding),
			PolicyVersion: text(policy, "metadata", "resourceVersion"), BindingVersion: text(binding, "metadata", "resourceVersion"),
		})
	}
	return result, nil
}

func matchesElasticPlacementAdmission(current, desired object, owner string) bool {
	kind := text(desired, "kind")
	if !recoveredNativeObject(current, "admissionregistration.k8s.io/v1", kind, "") ||
		text(current, "metadata", "name") != text(desired, "metadata", "name") ||
		text(current, "metadata", "annotations", elasticEvacuationOwner) != owner {
		return false
	}
	spec := maps.Clone(valueObject(current, "spec"))
	if spec == nil {
		return false
	}
	if kind == "ValidatingAdmissionPolicy" {
		if !elasticPlacementPolicyCompiled(current) {
			return false
		}
		constraints := maps.Clone(valueObject(spec, "matchConstraints"))
		for _, field := range []string{"objectSelector", "namespaceSelector"} {
			if selector, ok := constraints[field].(object); ok && len(selector) == 0 {
				delete(constraints, field)
			}
		}
		spec["matchConstraints"] = constraints
	}
	return reflect.DeepEqual(spec, valueObject(desired, "spec"))
}

func elasticPlacementPolicyCompiled(policy object) bool {
	generation, known := value(policy, "metadata", "generation").(float64)
	checking, checked := value(policy, "status", "typeChecking").(object)
	warnings, hasWarnings := checking["expressionWarnings"]
	warningList, valid := warnings.([]any)
	return known && generation > 0 && value(policy, "status", "observedGeneration") == generation &&
		checked && (!hasWarnings || valid && len(warningList) == 0)
}

// Close new Pod placements before the Service baseline and drain, including a
// scheduler binding already in flight before cordon. The policies stay with the
// evacuation until provider absence or confirmed safe cancellation. The
// final Longhorn fence also closes placements from a controller's stale cache.
func elasticPlacementFences(target elasticEvacuationTarget) ([]elasticPlacementFence, error) {
	if !elasticNodeName.MatchString(target.Node) || target.NodeUID == "" || target.Ownership == "" {
		return nil, errors.New("the final placement fence needs one owned elastic worker")
	}
	identity := sha256.Sum256([]byte(target.Node + "\x00" + target.NodeUID + "\x00" + target.Ownership))
	prefix := fmt.Sprintf("longhorn-elastic-%x", identity[:8])
	metadata := func(name string) object {
		return object{"name": name, "annotations": object{elasticEvacuationOwner: target.Ownership}}
	}
	var result []elasticPlacementFence
	for _, scope := range []struct {
		suffix, destination, group, version string
		resources, operations               []any
	}{
		{"pod", "object.spec.?nodeName.orValue('')", "", "v1", []any{"pods"}, []any{"CREATE"}},
		{"bind", "object.target.name", "", "v1", []any{"pods/binding", "bindings"}, []any{"CREATE"}},
		{"storage", "object.spec.?nodeID.orValue('')", "longhorn.io", "v1beta2",
			[]any{"replicas", "engines", "enginefrontends", "shards", "shardgroups"}, []any{"CREATE", "UPDATE"}},
	} {
		name := prefix + "-" + scope.suffix
		policy := object{
			"failurePolicy": "Fail",
			"matchConstraints": object{
				"matchPolicy": "Exact",
				"resourceRules": []any{object{
					"apiGroups": []any{scope.group}, "apiVersions": []any{scope.version}, "operations": scope.operations,
					"resources": scope.resources, "scope": "Namespaced",
				}},
			},
			"validations": []any{object{
				"expression": scope.destination + " != '" + target.Node + "'",
				"message":    "This elastic worker is completing storage evacuation.",
				"reason":     "Forbidden",
			}},
		}
		if scope.group == "longhorn.io" {
			policy["matchConditions"] = []any{object{
				"name": "longhorn-system-namespace", "expression": "request.namespace == 'longhorn-system'",
			}}
		}
		result = append(result, elasticPlacementFence{
			Policy: object{
				"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicy", "metadata": metadata(name),
				"spec": policy,
			},
			Binding: object{
				"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicyBinding", "metadata": metadata(name),
				"spec": object{"policyName": name, "validationActions": []any{"Deny"}},
			},
		})
	}
	return result, nil
}
