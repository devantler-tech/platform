package main

const (
	pairedRestoreNamespace = "portal-recovery-"
	pairedRestoreReader    = "removal-replay"
	restoreRBAC            = "rbac.authorization.k8s.io"
)

// pairedRestoreHoldPlan prepares the isolation boundary before either restore
// starts. Later, separate policies may grant the precise connectivity needed
// within the run but cannot override the explicit denies to production.
func pairedRestoreHoldPlan(run string) (object, error) {
	if !digits.MatchString(run) {
		return nil, errRefused
	}
	ns := pairedRestoreNamespace + run
	namespace := metadata(ns, "", run)
	delete(namespace, "namespace")
	namespace["labels"].(object)["pod-security.kubernetes.io/enforce"] = "restricted"

	const namespaceLabel = "k8s:io.kubernetes.pod.namespace"
	policy := object{
		"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata(isolationPolicy, ns, run),
		"spec": object{
			"endpointSelector":  object{},
			"enableDefaultDeny": object{"ingress": true, "egress": true},
			"ingressDeny":       []any{object{"fromEntities": []any{"ingress", "world"}}},
			"egressDeny": []any{object{"toEndpoints": []any{
				object{"matchLabels": object{namespaceLabel: sourceNamespace}},
				object{"matchLabels": object{namespaceLabel: "customer-identity"}},
			}}},
		},
	}
	rules := []any{
		pairedRestoreGet("", "services", "portal-restore-rw", "accounts-restore"),
		pairedRestoreGet("postgresql.cnpg.io", "clusters", "portal-restore", "identity-restore"),
		pairedRestoreGet("cilium.io", "ciliumnetworkpolicies", isolationPolicy),
	}
	items := []object{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		policy,
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata(pairedRestoreReader, ns, run), "automountServiceAccountToken": false},
		{"apiVersion": restoreRBAC + "/v1", "kind": "Role", "metadata": metadata(pairedRestoreReader, ns, run), "rules": rules},
		{
			"apiVersion": restoreRBAC + "/v1", "kind": "RoleBinding", "metadata": metadata(pairedRestoreReader, ns, run),
			"subjects": []any{object{"kind": "ServiceAccount", "name": pairedRestoreReader, "namespace": ns}},
			"roleRef":  object{"apiGroup": restoreRBAC, "kind": "Role", "name": pairedRestoreReader},
		},
	}
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

// Namespace reads are cluster scoped. Bind the read permission to the only
// named recovery account and the lifetime of the exact restored namespace.
func pairedRestoreNamespaceReader(run string, live object) (object, error) {
	ns := pairedRestoreNamespace + run
	namespaceUID := str(live, "metadata", "uid")
	if !digits.MatchString(run) || str(live, "apiVersion") != "v1" || str(live, "kind") != "Namespace" ||
		str(live, "metadata", "name") != ns || str(live, "metadata", "namespace") != "" || !uuid.MatchString(namespaceUID) ||
		str(live, "metadata", "labels", ownerKey) != run || str(live, "metadata", "labels", "app.kubernetes.io/managed-by") != "github-actions" ||
		str(live, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" ||
		value(live, "metadata", "deletionTimestamp") != nil || str(live, "status", "phase") != "Active" {
		return nil, errRefused
	}
	meta := metadata(ns, "", run)
	delete(meta, "namespace")
	meta["ownerReferences"] = []any{object{"apiVersion": "v1", "kind": "Namespace", "name": ns, "uid": namespaceUID}}
	items := []object{
		{
			"apiVersion": restoreRBAC + "/v1", "kind": "ClusterRole", "metadata": meta,
			"rules": []any{pairedRestoreGet("", "namespaces", ns)},
		},
		{
			"apiVersion": restoreRBAC + "/v1", "kind": "ClusterRoleBinding", "metadata": meta,
			"subjects": []any{object{"kind": "ServiceAccount", "name": pairedRestoreReader, "namespace": ns}},
			"roleRef":  object{"apiGroup": restoreRBAC, "kind": "ClusterRole", "name": ns},
		},
	}
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

func pairedRestoreGet(group, resource string, names ...any) object {
	return object{"apiGroups": []any{group}, "resources": []any{resource}, "resourceNames": names, "verbs": []any{"get"}}
}
