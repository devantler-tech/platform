package main

// The protected caller records the namespace and policy it created before
// planning the empty destinations for the fictional database archives.
type pairedFixtureHold struct {
	NamespaceUID string                `json:"namespaceUid"`
	Policy       pairedRestoreRevision `json:"policy"`
}

func (k client) planPairedFixtureDatabases(run, image string, hold pairedFixtureHold) (object, error) {
	if !digits.MatchString(run) || !imagePattern.MatchString(image) ||
		!distinctPairedResourceUIDs(hold.NamespaceUID, hold.Policy.UID) || !hold.Policy.valid() {
		return nil, errRefused
	}
	namespace := pairedRestoreNamespace + run
	if !k.pairedFixtureHoldActive(run, namespace, hold) {
		return nil, errRefused
	}
	class, err := k.get("", "storageclasses.storage.k8s.io", storageClass)
	if err != nil || str(class, "apiVersion") != "storage.k8s.io/v1" || str(class, "kind") != "StorageClass" ||
		str(class, "metadata", "name") != storageClass || value(class, "metadata", "deletionTimestamp") != nil ||
		str(class, "provisioner") != "csi.hetzner.cloud" || str(class, "reclaimPolicy") != "Delete" ||
		str(class, "volumeBindingMode") != "WaitForFirstConsumer" {
		return nil, errRefused
	}
	if !k.pairedFixtureHoldActive(run, namespace, hold) || k.ctx.Err() != nil {
		return nil, errRefused
	}
	items := append([]object{pairedFixtureDatabaseConnectivity(run, namespace)}, pairedFixtureDatabases(run, namespace, image)...)
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

func pairedFixtureDatabases(run, namespace, image string) []object {
	return []object{
		pairedFixtureDatabase(run, namespace, image, "portal-restore", databaseName, databaseOwner),
		pairedFixtureDatabase(run, namespace, image, "identity-restore", "zitadel", "zitadel"),
	}
}

func pairedFixtureDatabaseConnectivity(run, namespace string) object {
	egress := []any{object{"toEntities": []any{"kube-apiserver"}}}
	return pairedNetworkPolicy("fixture-database-api", namespace, run, pairedFixtureDatabaseLabels(run), "egress", egress)
}

func (k client) pairedFixtureHoldActive(run, namespace string, hold pairedFixtureHold) bool {
	if _, err := k.pairedNamespace(run, namespace, hold.NamespaceUID); err != nil {
		return false
	}
	_, err := k.pairedRestorePolicy(run, namespace, hold.Policy)
	return err == nil
}

func pairedFixtureDatabaseLabels(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": "paired-restore-db"}
}

func pairedFixtureDatabase(run, namespace, image, name, database, owner string) object {
	spec := restoreClusterSpec(image, "10Gi")
	spec["inheritedMetadata"] = object{"labels": pairedFixtureDatabaseLabels(run)}
	spec["bootstrap"] = object{"initdb": object{"database": database, "owner": owner}}
	if database == databaseName {
		spec["managed"] = object{"roles": []any{object{
			"name": "portal_runtime", "ensure": "present", "login": true, "inherit": false,
			"passwordSecret": object{"name": pairedFixtureRuntimeSecret},
		}}}
	}
	return object{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": metadata(name, namespace, run), "spec": spec}
}
