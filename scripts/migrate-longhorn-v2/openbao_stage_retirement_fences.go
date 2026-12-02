package main

import (
	"strconv"
	"strings"
)

func openBaoStageRetirementFences(destination openBaoStorageRebind) ([]object, error) {
	pv, claim, backend := destination.DestinationPV, destination.StagingClaim, destination.DestinationVolume
	if !destination.valid() || !openBaoPairIdentity(pv, "", pv.Name) ||
		!openBaoPairIdentity(claim, openBaoNamespace, claim.Name) ||
		!openBaoPairIdentity(backend, "longhorn-system", pv.Name) {
		return nil, errOpenBaoProviderStorage
	}
	kind, _, _ := strings.Cut(destination.Source.PVC.Name, "-")
	prefix := "lh-openbao-retire-" + kind + "-" + destination.Run
	quote := strconv.Quote
	namespace := quote(openBaoNamespace)
	pvReference := func(root string) string {
		return "(" + root + ".metadata.name == " + quote(pv.Name) +
			" || (has(" + root + ".spec.csi) && " + root + ".spec.csi.volumeHandle == " + quote(backend.Name) + ")" +
			" || (has(" + root + ".spec.claimRef) && " + root + ".spec.claimRef.namespace == " + namespace +
			" && " + root + ".spec.claimRef.name == " + quote(claim.Name) + "))"
	}
	claimReference := func(root string) string {
		return "((request.namespace == " + namespace + " && " + root + ".metadata.name == " + quote(claim.Name) +
			") || (has(" + root + ".spec.volumeName) && " + root + ".spec.volumeName == " + quote(pv.Name) + "))"
	}
	sameIdentity := func(id benchmarkResource) []string {
		return []string{`request.operation == "UPDATE"`, "object.metadata.name == " + quote(id.Name),
			"dyn(object.metadata).uid == " + quote(id.UID), "dyn(oldObject.metadata).uid == " + quote(id.UID)}
	}
	pvInvariant := append(sameIdentity(pv),
		"has(object.spec.csi) && has(oldObject.spec.csi) && object.spec.csi == oldObject.spec.csi",
		`object.spec.csi.driver == "driver.longhorn.io"`, "object.spec.csi.volumeHandle == "+quote(backend.Name),
		"has(object.spec.claimRef) && has(oldObject.spec.claimRef) && object.spec.claimRef == oldObject.spec.claimRef",
		"object.spec.claimRef.namespace == "+namespace, "object.spec.claimRef.name == "+quote(claim.Name),
		"dyn(object.spec.claimRef).uid == "+quote(claim.UID), `object.spec.storageClassName == "longhorn-v2"`,
		`(object.spec.persistentVolumeReclaimPolicy == "Delete" || (object.spec.persistentVolumeReclaimPolicy == "Retain" && oldObject.spec.persistentVolumeReclaimPolicy == "Retain"))`)
	claimInvariant := append(sameIdentity(claim), "request.namespace == "+namespace, "object.spec == oldObject.spec",
		"object.spec.volumeName == "+quote(pv.Name), `object.spec.storageClassName == "longhorn-v2"`)
	podReference := "request.namespace == " + namespace + " && has(object.spec.volumes) && " +
		"object.spec.volumes.exists(volume, has(volume.persistentVolumeClaim) && volume.persistentVolumeClaim.claimName == " + quote(claim.Name) + ")"
	policies := []object{
		benchmarkReferencePolicy(prefix+"-pv", "", "v1", "Cluster", []any{"persistentvolumes", "persistentvolumes/status"},
			pvReference("object")+" || (oldObject != null && "+pvReference("oldObject")+")", strings.Join(pvInvariant, " && ")),
		benchmarkReferencePolicy(prefix+"-pvc", "", "v1", "Namespaced", []any{"persistentvolumeclaims", "persistentvolumeclaims/status"},
			claimReference("object")+" || (oldObject != null && "+claimReference("oldObject")+")", strings.Join(claimInvariant, " && ")),
		benchmarkReferencePolicy(prefix+"-pod", "", "v1", "Namespaced", []any{"pods"}, podReference, "false"),
	}
	for _, policy := range policies {
		spec := valueObject(policy, "spec")
		spec["matchConditions"].([]any)[0].(object)["name"] = "references-openbao-retirement-storage"
		spec["validations"].([]any)[0].(object)["message"] = "This OpenBao staging storage is completing guarded retirement."
	}
	return policies, nil
}
