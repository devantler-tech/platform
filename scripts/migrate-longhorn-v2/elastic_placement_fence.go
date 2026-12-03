package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
)

type elasticPlacementFence struct {
	Policy, Binding object
}

// Close new Pod placements after draining, including a scheduler binding
// already in flight before cordon. These objects remain owned by the same
// evacuation until provider absence or confirmed safe cancellation. The
// Longhorn fence also closes placements from a controller's stale cache.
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
