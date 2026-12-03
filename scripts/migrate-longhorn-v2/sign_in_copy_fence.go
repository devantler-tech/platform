package main

import "strconv"

const signInCopyFenceDenied = "The Codex sign-in claims are temporarily fenced during their storage migration"

func signInCopyFence(run, source, executor string) object {
	claim := "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == "
	original, destination := claim+strconv.Quote(signInCopyOriginal), claim+strconv.Quote(signInCopyTarget)
	reserved := "has(object.metadata.name) && object.metadata.name == " + strconv.Quote("lh-sign-in-copy-"+run)
	affected := "(" + reserved + ") || (has(object.spec.volumes) && object.spec.volumes.exists(v, (" + original + ") || (" + destination + ")))"
	sourceReadOnly := "object.spec.volumes.exists_one(v, " + original +
		" && has(v.persistentVolumeClaim.readOnly) && v.persistentVolumeClaim.readOnly)"
	copier := reserved +
		" && request.userInfo.username == " + strconv.Quote(executor) +
		" && has(object.metadata.labels) && " + strconv.Quote(signInCopyLabel) +
		" in object.metadata.labels && object.metadata.labels[" + strconv.Quote(signInCopyLabel) + "] == " + strconv.Quote(run) +
		" && has(object.metadata.annotations) && " + strconv.Quote(signInCopyOwner) +
		" in object.metadata.annotations && object.metadata.annotations[" + strconv.Quote(signInCopyOwner) + "] == " + strconv.Quote(run+":"+source) +
		" && has(object.spec.volumes)" +
		" && !object.spec.volumes.exists(v, (" + original + ") && (!has(v.persistentVolumeClaim.readOnly) || !v.persistentVolumeClaim.readOnly))" +
		" && " + sourceReadOnly + " && object.spec.volumes.exists_one(v, " + destination + ")"
	fence := corootKeeperAdmissionFence("lh-sign-in-pod-"+run, run+":"+source, "pods",
		"!("+affected+") || ("+copier+")", signInCopyFenceDenied)
	valueObject(fence, "metadata")["annotations"] = object{signInCopyOwner: run + ":" + source}
	valueObject(fence, "spec")["matchConditions"] = []any{object{
		"name": "codex-sign-in-namespace", "expression": "request.namespace == " + strconv.Quote(signInCopyNamespace),
	}}
	return fence
}
