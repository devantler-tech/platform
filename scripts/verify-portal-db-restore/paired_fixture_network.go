package main

import "reflect"

func pairedFixtureHeldPolicyPlan(run, namespace string) []object {
	identity := pairedFixtureIdentityPolicies(run, namespace)
	guard := pairedFixtureGuardPolicies(run, namespace)
	broker := pairedFixtureBrokerPolicies(run, namespace)
	portal := pairedFixturePortalPolicies(run, namespace)
	gateway := pairedFixtureGatewayPolicies(run, namespace)
	return []object{
		{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy",
			"metadata": metadata(isolationPolicy, namespace, run), "spec": pairedRestoreIsolation()},
		pairedFixtureDatabaseConnectivity(run, namespace),
		identity[0], identity[1], guard[0], guard[1], guard[2], broker[0], broker[1],
		portal[0], portal[1], portal[2], gateway[0], gateway[1],
	}
}

// All namespaced allow rules are additive. Check the complete fixture policy
// inventory, since checking only known policy names would miss another allow.
// The recovery rehearsal needs a network probe to observe packet denial.
func (k client) matchesPairedFixtureHeldNetwork(binding pairedRestoreBinding, extra ...object) bool {
	run := binding.Run
	if !digits.MatchString(run) {
		return false
	}
	namespace := pairedRestoreNamespace + run
	standard, err := k.list(namespace, "networkpolicies.networking.k8s.io")
	if err != nil || len(standard) != 0 {
		return false
	}
	live, err := k.list(namespace, "ciliumnetworkpolicies.cilium.io")
	wanted := append(pairedFixtureHeldPolicyPlan(run, namespace), extra...)
	if err != nil || len(live) != len(wanted) {
		return false
	}
	expected := make(map[string]object, len(wanted))
	for _, policy := range wanted {
		expected[str(policy, "metadata", "name")] = policy
	}
	seenUIDs := map[string]bool{binding.NamespaceUID: true}
	for _, policy := range live {
		name, uid := str(policy, "metadata", "name"), str(policy, "metadata", "uid")
		planned, known := expected[name]
		if !known || seenUIDs[uid] || !uuid.MatchString(uid) ||
			!matchesPairedResource(policy, "cilium.io/v2", "CiliumNetworkPolicy", run, namespace, name) ||
			value(policy, "metadata", "generation") != float64(1) || policy["specs"] != nil ||
			!reflect.DeepEqual(policy["spec"], planned["spec"]) ||
			name == isolationPolicy && !binding.Policy.matches(policy) {
			return false
		}
		seenUIDs[uid] = true
		delete(expected, name)
	}
	return k.matchesPairedRestoreBinding(binding)
}
