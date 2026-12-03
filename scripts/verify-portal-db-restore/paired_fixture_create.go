package main

import "reflect"

// Install only this run's empty destinations. A failure leaves the hold in
// place so the protected caller can clean up using its saved namespace UID.
func (k client) createPairedFixtureDatabases(run, image string, hold pairedFixtureHold) (pairedRestoreAuthority, error) {
	plan, err := k.planPairedFixtureDatabases(run, image, hold)
	if err != nil {
		return pairedRestoreAuthority{}, err
	}
	namespace := pairedRestoreNamespace + run
	items := plan["items"].([]object)
	connectivity := items[0]
	policyName := str(connectivity, "metadata", "name")
	current, err := k.get(namespace, "ciliumnetworkpolicies.cilium.io", policyName)
	if err != nil || current != nil {
		return pairedRestoreAuthority{}, errRefused
	}
	databases := items[1:]
	for _, spec := range databases {
		current, err := k.get(namespace, "clusters.postgresql.cnpg.io", str(spec, "metadata", "name"))
		if err != nil || current != nil {
			return pairedRestoreAuthority{}, errRefused
		}
	}
	if !k.pairedFixtureHoldActive(run, namespace, hold) {
		return pairedRestoreAuthority{}, errRefused
	}
	installed, err := k.create(connectivity)
	network := pairedRestoreRevision{UID: str(installed, "metadata", "uid"), Generation: 1}
	if err != nil || !distinctPairedResourceUIDs(hold.NamespaceUID, hold.Policy.UID, network.UID) {
		return pairedRestoreAuthority{}, errRefused
	}
	checkHold := func() bool {
		live, err := k.get(namespace, "ciliumnetworkpolicies.cilium.io", policyName)
		return err == nil && matchesPairedResource(live, "cilium.io/v2", "CiliumNetworkPolicy", run, namespace, policyName) &&
			network.matches(live) && reflect.DeepEqual(live["spec"], connectivity["spec"]) &&
			k.pairedFixtureHoldActive(run, namespace, hold)
	}
	authority := pairedRestoreAuthority{NamespaceUID: hold.NamespaceUID, Policy: hold.Policy}
	revisions := []*pairedRestoreRevision{&authority.Portal, &authority.Identity}
	for index, spec := range databases {
		if !checkHold() {
			return pairedRestoreAuthority{}, errRefused
		}
		created, err := k.create(spec)
		rev := pairedRestoreRevision{UID: str(created, "metadata", "uid"), Generation: 1}
		if err != nil || !distinctPairedResourceUIDs(hold.NamespaceUID, hold.Policy.UID, network.UID, rev.UID) ||
			!rev.matches(created) || !matchesFixtureDatabasePlan(created, spec, run, namespace) {
			return pairedRestoreAuthority{}, errRefused
		}
		*revisions[index] = rev
	}
	if !authority.valid() {
		return pairedRestoreAuthority{}, errRefused
	}
	for _, spec := range databases {
		name := str(spec, "metadata", "name")
		if !checkHold() {
			return pairedRestoreAuthority{}, errRefused
		}
		if _, err := k.call(namespace, nil, "wait", "--for=condition=Ready", "cluster.postgresql.cnpg.io/"+name, "--timeout=15m"); err != nil {
			return pairedRestoreAuthority{}, errRefused
		}
	}
	for index, spec := range databases {
		name := str(spec, "metadata", "name")
		live, err := k.pairedRestoreCluster(run, namespace, name, *revisions[index])
		if err != nil || number(live, "status", "readyInstances") != 1 || !matchesFixtureDatabasePlan(live, spec, run, namespace) {
			return pairedRestoreAuthority{}, errRefused
		}
	}
	if !checkHold() || k.ctx.Err() != nil {
		return pairedRestoreAuthority{}, errRefused
	}
	return authority, nil
}

func matchesFixtureDatabasePlan(live, expected object, run, namespace string) bool {
	name := str(expected, "metadata", "name")
	if !matchesPairedResource(live, "postgresql.cnpg.io/v1", "Cluster", run, namespace, name) ||
		number(live, "spec", "instances") != 1 || str(live, "spec", "imageName") != str(expected, "spec", "imageName") ||
		value(live, "spec", "enableSuperuserAccess") != false || str(live, "spec", "storage", "storageClass") != storageClass ||
		value(live, "spec", "plugins") != nil || value(live, "spec", "externalClusters") != nil ||
		value(live, "spec", "backup") != nil || value(live, "spec", "bootstrap", "recovery") != nil ||
		value(live, "spec", "bootstrap", "pg_basebackup") != nil ||
		!reflect.DeepEqual(value(live, "spec", "inheritedMetadata", "labels"), pairedFixtureDatabaseLabels(run)) ||
		str(live, "spec", "bootstrap", "initdb", "database") != str(expected, "spec", "bootstrap", "initdb", "database") ||
		str(live, "spec", "bootstrap", "initdb", "owner") != str(expected, "spec", "bootstrap", "initdb", "owner") {
		return false
	}
	role, _ := value(live, "spec", "managed", "roles").([]any)
	if name == "identity-restore" {
		return len(role) == 0
	}
	return matchesFixturePortalRuntimeRole(role)
}

func matchesFixturePortalRuntimeRole(role []any) bool {
	if len(role) != 1 {
		return false
	}
	runtime, _ := role[0].(object)
	for _, field := range []string{"superuser", "createdb", "createrole", "replication", "bypassrls", "disablePassword"} {
		if setting := runtime[field]; setting != nil && setting != false {
			return false
		}
	}
	if memberships := runtime["inRoles"]; memberships != nil {
		names, ok := memberships.([]any)
		if !ok || len(names) != 0 {
			return false
		}
	}
	return str(runtime, "name") == "portal_runtime" && str(runtime, "ensure") == "present" &&
		value(runtime, "login") == true && value(runtime, "inherit") == false &&
		str(runtime, "passwordSecret", "name") == pairedFixtureRuntimeSecret
}
