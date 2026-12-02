package main

import (
	"crypto/rand"
	"encoding/base64"
	"reflect"
)

const pairedFixtureRuntimeSecret = "paired-fixture-portal-runtime"
const pairedCreationMarkAnnotation = "platform.devantler.tech/restore-proof-creation-mark"

// Commit the namespace UID to the protected workflow before installing
// anything inside it. Cleanup uses the same UID if any later phase fails.
func (k client) createPairedNamespace(run, mark string) (string, error) {
	plan, err := pairedRestoreHoldPlan(run)
	if err != nil || !pairedReplaySHA256.MatchString(mark) {
		return "", errRefused
	}
	namespace := plan["items"].([]object)[0]
	namespace["metadata"].(object)["annotations"] = object{pairedCreationMarkAnnotation: mark}
	created, err := k.create(namespace)
	if err != nil || !validPairedRestoreNamespace(run, created) ||
		str(created, "metadata", "annotations", pairedCreationMarkAnnotation) != mark {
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
	if !k.pairedReadersInstalled(run, readers) || !k.pairedFixtureHoldActive(run, namespace, hold) {
		return pairedFixtureHold{}, errRefused
	}
	if err := k.installPairedFixtureRuntimeSecret(run, namespace, hold); err != nil {
		return pairedFixtureHold{}, errRefused
	}
	return hold, nil
}

// CNPG and the fictional portal use the same newly generated login. The
// protected caller receives only the hold receipt, never the secret data.
func (k client) installPairedFixtureRuntimeSecret(run, namespace string, hold pairedFixtureHold) error {
	meta := metadata(pairedFixtureRuntimeSecret, namespace, run)
	meta["labels"].(object)["cnpg.io/reload"] = "true"
	meta["ownerReferences"] = []any{object{
		"apiVersion": "v1", "kind": "Namespace", "name": namespace, "uid": hold.NamespaceUID,
	}}
	data := object{
		"username": base64.StdEncoding.EncodeToString([]byte("portal_runtime")),
		"password": base64.StdEncoding.EncodeToString([]byte(rand.Text())),
	}
	const secretType = "kubernetes.io/basic-auth"
	expected := object{"apiVersion": "v1", "kind": "Secret", "metadata": meta, "type": secretType, "immutable": true, "data": data}
	created, err := k.create(expected)
	uid := str(created, "metadata", "uid")
	if err != nil || !distinctPairedResourceUIDs(hold.NamespaceUID, hold.Policy.UID, uid) {
		return errRefused
	}
	live, err := k.get(namespace, "secrets", pairedFixtureRuntimeSecret)
	if err != nil || !matchesPairedResource(live, "v1", "Secret", run, namespace, pairedFixtureRuntimeSecret) ||
		str(live, "metadata", "uid") != uid || value(live, "immutable") != true || str(live, "type") != secretType ||
		str(live, "metadata", "labels", "cnpg.io/reload") != "true" ||
		!reflect.DeepEqual(value(live, "metadata", "ownerReferences"), meta["ownerReferences"]) ||
		!reflect.DeepEqual(live["data"], data) || !k.pairedFixtureHoldActive(run, namespace, hold) {
		return errRefused
	}
	return k.ctx.Err()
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
