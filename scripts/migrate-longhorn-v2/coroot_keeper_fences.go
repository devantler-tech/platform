package main

import "strconv"

const (
	corootKeeperFenceOwner        = "storage.platform.devantler.tech/coroot-keeper-fence-owner"
	corootKeeperPodFenceMessage   = "This Keeper member is temporarily fenced during its storage migration"
	corootKeeperClaimFenceMessage = "This Keeper claim must bind only to its prepared Longhorn V2 destination"
)

func corootAdmissionFence(name, ownerAnnotation, owner, resource, expression, message string) object {
	return object{
		"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy",
		"metadata": object{"name": name, "annotations": object{ownerAnnotation: owner}},
		"spec": object{
			"failurePolicy": "Fail",
			"matchConstraints": object{
				"matchPolicy": "Equivalent", "namespaceSelector": object{}, "objectSelector": object{},
				"resourceRules": []any{object{
					"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE"},
					"resources": []any{resource}, "scope": "Namespaced",
				}},
			},
			"matchConditions": []any{object{"name": "observability-namespace", "expression": "request.namespace == " + strconv.Quote(corootKeeperNamespace)}},
			"validations":     []any{object{"message": message, "expression": expression, "reason": "Forbidden"}},
		},
	}
}

func corootKeeperPodFence(name, owner, pod, claim, copyPod, executor string) object {
	return corootKeeperAdmissionFence(name, owner, "pods",
		corootPodFenceExpression(pod, claim, copyPod, executor), corootKeeperPodFenceMessage)
}

func corootKeeperAdmissionFence(name, owner, resource, expression, message string) object {
	return corootAdmissionFence(name, corootKeeperFenceOwner, owner, resource, expression, message)
}

func corootPodFenceExpression(pod, claim, copyPod, executor string) string {
	mount := "has(object.spec.volumes) && object.spec.volumes.exists(v, has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " +
		strconv.Quote(claim) + ")"
	isOriginal := "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(claim)
	allowedMount := "has(object.spec.volumes) && object.spec.volumes.exists_one(v, " + isOriginal +
		") && object.spec.volumes.all(v, !(" + isOriginal + ") || (has(v.persistentVolumeClaim.readOnly) && v.persistentVolumeClaim.readOnly))"
	copyMatches := "has(object.metadata.name) && object.metadata.name == " + strconv.Quote(copyPod) +
		" && request.userInfo.username == " + strconv.Quote(executor) + " && (" + allowedMount + ")"
	blocked := "(has(object.metadata.name) && object.metadata.name == " + strconv.Quote(pod) + ") || (" + mount + ")"
	return "!(" + blocked + ") || (" + copyMatches + ")"
}

func corootStagedCopyPodExpression(member, claim, stage, copyPod, executor string) string {
	stageVolume := "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(stage)
	originalVolume := "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(claim)
	stageMount := "has(object.spec.volumes) && object.spec.volumes.exists(v, " + stageVolume + ")"
	copyMounts := "has(object.metadata.name) && object.metadata.name == " + strconv.Quote(copyPod) +
		" && request.userInfo.username == " + strconv.Quote(executor) +
		" && object.spec.volumes.exists_one(v, " + stageVolume + ") && object.spec.volumes.exists_one(v, " + originalVolume + ")"
	return "(" + corootPodFenceExpression(member, claim, copyPod, executor) +
		") && (!(" + stageMount + ") || (" + copyMounts + "))"
}

func corootStagedCopyClaimExpression(claim, stage, targetPV, executor string) string {
	authorizedClaim := "request.userInfo.username == " + strconv.Quote(executor) + " && " +
		corootClaimBindingExpression(targetPV)
	return "(!has(object.metadata.name) || object.metadata.name != " + strconv.Quote(stage) +
		") && (" + corootClaimFenceExpression(claim, authorizedClaim) + ")"
}

func corootKeeperClaimFence(name, owner, claim, targetPV string) object {
	return corootKeeperAdmissionFence(name, owner, "persistentvolumeclaims",
		corootClaimFenceExpression(claim, corootClaimBindingExpression(targetPV)), corootKeeperClaimFenceMessage)
}

func corootClaimBindingExpression(targetPV string) string {
	return `has(object.spec.storageClassName) && object.spec.storageClassName == "longhorn-v2" && ` +
		"has(object.spec.volumeName) && object.spec.volumeName == " + strconv.Quote(targetPV) +
		` && object.spec.accessModes == ["ReadWriteOnce"] && object.spec.volumeMode == "Filesystem" && ` +
		`!has(object.spec.dataSource) && !has(object.spec.dataSourceRef)`
}

func corootClaimFenceExpression(claim, approved string) string {
	affected := "has(object.metadata.name) && object.metadata.name == " + strconv.Quote(claim)
	return "!(" + affected + ") || (" + approved + ")"
}
