package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"

	"gopkg.in/yaml.v3"
)

// The pinned output of the add-default-deny policy. test-namespace-defaults.sh
// proves that the policy generates exactly these objects.
const namespacePolicySource = "scripts/tests/namespace-defaults/expected.yaml"

type namespacePolicy struct {
	api, rule string
	spec      object
}

// Only the reviewed namespace policy generators may leave untracked resources
// in the disposable namespace. Their specs remain owned by declarative source.
func readNamespacePolicies(input io.Reader) (map[string]namespacePolicy, error) {
	data, err := io.ReadAll(io.LimitReader(input, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("namespace-policy-source")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	wanted := map[string]string{"CiliumNetworkPolicy/default-deny": "generate-default-deny", "CiliumNetworkPolicy/allow-dns": "generate-allow-dns", "CiliumNetworkPolicy/allow-cnpg-operator": "generate-allow-cnpg-operator", "NetworkPolicy/default-deny": "generate-default-deny-networkpolicy"}
	policies := map[string]namespacePolicy{}
	for {
		var generated object
		if err := decoder.Decode(&generated); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, errors.New("namespace-policy-source")
		}
		metadata := child(generated, "metadata")
		key := text(generated, "kind") + "/" + text(metadata, "name")
		if _, limit := generatedLimits[key]; limit {
			continue
		}
		ruleName, ok := wanted[key]
		api := "cilium.io/v2"
		if text(generated, "kind") == "NetworkPolicy" {
			api = "networking.k8s.io/v1"
		}
		_, duplicate := policies[key]
		if !ok || duplicate || text(child(metadata, "labels"), "generate.kyverno.io/rule-name") != ruleName || text(generated, "apiVersion") != api {
			return nil, errors.New("namespace-policy-source")
		}
		encoded, err := json.Marshal(child(generated, "spec"))
		var spec object
		if err != nil || json.Unmarshal(encoded, &spec) != nil || len(spec) == 0 {
			return nil, errors.New("namespace-policy-source")
		}
		policies[key] = namespacePolicy{api: api, rule: ruleName, spec: spec}
	}
	if len(policies) != len(wanted) {
		return nil, errors.New("namespace-policy-source")
	}
	return policies, nil
}

func loadNamespacePolicies() (map[string]namespacePolicy, error) {
	source, err := os.Open(namespacePolicySource)
	if err != nil {
		return nil, errors.New("namespace-policy-source")
	}
	defer func() { _ = source.Close() }()
	return readNamespacePolicies(source)
}

func (p namespacePolicy) matches(o object, namespaceUID string) bool {
	return reflect.DeepEqual(child(o, "spec"), p.spec) && kyvernoGenerated(o, p.api, "add-default-deny", p.rule, namespaceUID)
}

// kyvernoGenerated binds an unowned object to the Kyverno rule that generated
// it for exactly this namespace, by the generate labels Kyverno writes.
func kyvernoGenerated(o object, api, policy, rule, namespaceUID string) bool {
	m := child(o, "metadata")
	if namespaceUID == "" || text(m, "uid") == "" || text(o, "apiVersion") != api || m["deletionTimestamp"] != nil || len(items(m, "ownerReferences")) != 0 {
		return false
	}
	for key := range o {
		if key != "apiVersion" && key != "kind" && key != "metadata" && key != "spec" && key != "status" {
			return false
		}
	}
	labels := child(m, "labels")
	for key, expected := range map[string]string{"app.kubernetes.io/managed-by": "kyverno", "generate.kyverno.io/policy-name": policy, "generate.kyverno.io/policy-namespace": "", "generate.kyverno.io/rule-name": rule, "generate.kyverno.io/trigger-group": "", "generate.kyverno.io/trigger-kind": "Namespace", "generate.kyverno.io/trigger-namespace": "", "generate.kyverno.io/trigger-uid": namespaceUID, "generate.kyverno.io/trigger-version": "v1"} {
		actual, ok := labels[key].(string)
		if !ok || actual != expected {
			return false
		}
	}
	return true
}

// Kyverno also generates one LimitRange and one ResourceQuota in every
// namespace (add-default-limitrange and add-ns-quota). They hold no data and
// constrain only this namespace, so they are recognised by exact kind, name and
// generate labels; TestGeneratedLimitsMatchTheirDeclaredPolicies keeps this
// table equal to those policies.
var generatedLimits = map[string][2]string{
	"LimitRange/default-limitrange":       {"add-default-limitrange", "generate-limitrange"},
	"ResourceQuota/default-resourcequota": {"add-ns-quota", "generate-resourcequota"},
}

func generatedLimit(o object, namespaceUID string) bool {
	rule, ok := generatedLimits[text(o, "kind")+"/"+text(child(o, "metadata"), "name")]
	return ok && kyvernoGenerated(o, "v1", rule[0], rule[1], namespaceUID)
}
