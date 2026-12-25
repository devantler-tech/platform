package main

const cnpgHibernationAnnotation = "cnpg.io/hibernation"

func cnpgProofHibernated(cluster object) bool {
	if text(cluster, "metadata", "annotations", cnpgHibernationAnnotation) != "on" {
		return false
	}
	conditions, _ := value(cluster, "status", "conditions").([]any)
	confirmed := false
	for _, condition := range conditions {
		current, _ := condition.(object)
		if text(current, "type") == cnpgHibernationAnnotation {
			if confirmed || text(current, "status") != "True" || text(current, "reason") != "Hibernated" {
				return false
			}
			confirmed = true
		}
	}
	return confirmed
}

func cnpgProofHibernationPatch(record cnpgProofRecord, cluster object) ([]object, error) {
	if record.Cleaned || record.Phase != cnpgArchiveCredentialRetired || validateCNPGRestoreReceipt(record) != nil ||
		!recoveredNativeObject(cluster, "postgresql.cnpg.io/v1", "Cluster", record.RestoreReceipt.Cluster.Namespace) ||
		benchmarkIdentity(cluster) != record.RestoreReceipt.Cluster ||
		record.RestoreReceipt.Cluster.UID == record.Plan.Source.ClusterUID {
		return nil, errCNPGProofRetirementStorage
	}
	raw := value(cluster, "metadata", "annotations")
	if raw == nil {
		return []object{{"op": "add", "path": "/metadata/annotations", "value": object{cnpgHibernationAnnotation: "on"}}}, nil
	}
	annotations, ok := raw.(object)
	if !ok {
		return nil, errCNPGProofRetirementStorage
	}
	if mode, present := annotations[cnpgHibernationAnnotation]; present {
		if mode == "on" {
			return nil, nil
		}
		return nil, errCNPGProofRetirementStorage
	}
	return []object{{"op": "add", "path": "/metadata/annotations/cnpg.io~1hibernation", "value": "on"}}, nil
}
