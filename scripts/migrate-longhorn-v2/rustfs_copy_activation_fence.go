package main

import (
	"strconv"
	"strings"
)

const (
	rustFSActivationFenceMessage = "Only the owned RustFS ReplicaSet may use the exact V2 destination."
	rustFSReplicaSetController   = "system:serviceaccount:kube-system:replicaset-controller"
)

func rustFSActivationFence(r rustFSCopyRecord) (object, error) {
	if !r.valid() || r.ActivationReplicaSet == (benchmarkResource{}) {
		return nil, errRustFSCopy
	}
	policy := rustFSOwnedWriterFence(r, r.ActivationReplicaSet, r.Stage.Claim.Name, rustFSCopyOwner,
		"lh-rustfs-v2-writer-"+r.Run, rustFSActivationFenceMessage)
	excludeRustFSRetainedClaimDryRun(policy, r)
	return policy, nil
}

func rustFSOwnedWriterFence(r rustFSCopyRecord, rs benchmarkResource, claim, ownerAnnotation, name, message string) object {
	quote := strconv.Quote
	owner := r.Run + ":" + r.Source
	writer := strings.Join([]string{
		"has(object.metadata.ownerReferences) && object.metadata.ownerReferences.size() == 1",
		"object.metadata.ownerReferences.exists(o, o.apiVersion == 'apps/v1' && o.kind == 'ReplicaSet' && " +
			"o.name == " + quote(rs.Name) + " && dyn(o).uid == " + quote(rs.UID) +
			" && has(o.controller) && o.controller)",
		"has(object.metadata.annotations) && " + quote(ownerAnnotation) + " in object.metadata.annotations",
		"object.metadata.annotations[" + quote(ownerAnnotation) + "] == " + quote(owner),
		"object.spec.volumes.filter(v, has(v.persistentVolumeClaim)).size() == 1",
		"object.spec.volumes.exists(v, v.name == 'data' && has(v.persistentVolumeClaim) && " +
			"v.persistentVolumeClaim.claimName == " + quote(claim) +
			" && (!has(v.persistentVolumeClaim.readOnly) || !v.persistentVolumeClaim.readOnly))",
		"object.spec.containers.size() == 1 && object.spec.containers[0].name == " + quote(rustFSWorkload) +
			" && object.spec.containers[0].image == " + quote(rustFSImage),
	}, " && ")
	creation := "(request.operation == 'CREATE' && (request.userInfo.username == " +
		quote(rustFSReplicaSetController) + " || request.dryRun == true))"
	update := "(request.operation == 'UPDATE' && dyn(oldObject.metadata).uid == dyn(object.metadata).uid && " +
		"object.metadata.ownerReferences == oldObject.metadata.ownerReferences && object.spec == oldObject.spec)"
	policy := benchmarkReferencePolicy(name, "", "v1", "Namespaced", []any{"pods"},
		rustFSStorageConsumerMatch(r.Original.Claim.Name, r.Stage.Claim.Name), "("+creation+" || "+update+") && ("+writer+")")
	valueObject(policy, "metadata")["annotations"] = object{rustFSCopyOwner: owner}
	spec := valueObject(policy, "spec")
	value(spec, "matchConditions").([]any)[0].(object)["name"] = "references-rustfs-activation-claims"
	value(spec, "validations").([]any)[0].(object)["message"] = message
	return policy
}
