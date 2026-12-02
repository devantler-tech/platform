package main

import "reflect"

// Commit the namespace UID to the protected workflow before installing
// anything inside it. Cleanup uses the same UID if any later phase fails.
func (k client) createPairedNamespace(run string) (string, error) {
	plan, err := pairedRestoreHoldPlan(run)
	if err != nil {
		return "", err
	}
	created, err := k.create(plan["items"].([]object)[0])
	if err != nil || !validPairedRestoreNamespace(run, created) || k.ctx.Err() != nil {
		return "", errRefused
	}
	return str(created, "metadata", "uid"), nil
}

func (k client) installPairedHold(run, uid string) (pairedFixtureHold, error) {
	plan, err := pairedRestoreHoldPlan(run)
	if err != nil || !uuid.MatchString(uid) {
		return pairedFixtureHold{}, errRefused
	}
	namespace := pairedRestoreNamespace + run
	live, err := k.pairedNamespace(run, namespace, uid)
	if err != nil {
		return pairedFixtureHold{}, err
	}
	resources := plan["items"].([]object)
	bound, err := pairedRestoreNamespaceReader(run, live)
	if err != nil {
		return pairedFixtureHold{}, err
	}
	policy, err := k.create(resources[1])
	hold := pairedFixtureHold{NamespaceUID: uid, Policy: pairedRestoreRevision{UID: str(policy, "metadata", "uid"), Generation: 1}}
	if err != nil || !distinctPairedResourceUIDs(uid, hold.Policy.UID) ||
		!matchesPairedResource(policy, "cilium.io/v2", "CiliumNetworkPolicy", run, namespace, isolationPolicy) ||
		!hold.Policy.matches(policy) || !k.pairedFixtureHoldActive(run, namespace, hold) {
		return pairedFixtureHold{}, errRefused
	}
	readers := append(resources[2:], bound["items"].([]object)...)
	for _, expected := range readers {
		if _, err := k.pairedNamespace(run, namespace, uid); err != nil {
			return pairedFixtureHold{}, err
		}
		created, err := k.create(expected)
		if err != nil || !matchesPairedReader(created, expected, run) {
			return pairedFixtureHold{}, errRefused
		}
	}
	if !k.pairedReadersInstalled(run, readers) || !k.pairedFixtureHoldActive(run, namespace, hold) || k.ctx.Err() != nil {
		return pairedFixtureHold{}, errRefused
	}
	return hold, nil
}

func (k client) pairedNamespace(run, namespace, uid string) (object, error) {
	live, err := k.get("", "namespaces", namespace)
	if err != nil || !validPairedRestoreNamespace(run, live) || str(live, "metadata", "uid") != uid || k.ctx.Err() != nil {
		return nil, errRefused
	}
	return live, nil
}

func (k client) pairedReadersInstalled(run string, readers []object) bool {
	kinds := map[string]string{
		"ServiceAccount":     "serviceaccounts",
		"Role":               "roles." + restoreRBAC,
		"RoleBinding":        "rolebindings." + restoreRBAC,
		"ClusterRole":        "clusterroles." + restoreRBAC,
		"ClusterRoleBinding": "clusterrolebindings." + restoreRBAC,
	}
	for _, expected := range readers {
		kind := kinds[str(expected, "kind")]
		live, err := k.get(str(expected, "metadata", "namespace"), kind, str(expected, "metadata", "name"))
		if err != nil || !matchesPairedReader(live, expected, run) {
			return false
		}
	}
	return true
}

func matchesPairedReader(live, expected object, run string) bool {
	if !matchesPairedResource(live, str(expected, "apiVersion"), str(expected, "kind"), run,
		str(expected, "metadata", "namespace"), str(expected, "metadata", "name")) ||
		!reflect.DeepEqual(value(live, "metadata", "ownerReferences"), value(expected, "metadata", "ownerReferences")) {
		return false
	}
	for _, field := range []string{"automountServiceAccountToken", "rules", "aggregationRule", "subjects", "roleRef"} {
		if !reflect.DeepEqual(live[field], expected[field]) {
			return false
		}
	}
	return true
}
