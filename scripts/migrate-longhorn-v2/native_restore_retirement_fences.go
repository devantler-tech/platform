package main

import (
	"strconv"
	"strings"
)

// Allow the normal CSI reclaim transition on the original PV while keeping its
// binding immutable. A replacement claim or a second PV for this backend
// cannot enter through the controllers while these two policies are bound.
func nativeRestoreReclaimFences(record benchmarkRecord, seed canarySeedState, state nativeRestoreState) ([]object, error) {
	if state.Phase != "completed" || state.validate(record, seed) != nil {
		return nil, errNativeRestoreEvidence
	}
	return retainedCSIReclaimFences("lh-native-restore-reclaim", state.Run, retainedCSIReferences{
		pv: state.Resources["PersistentVolume"], claim: state.Resources["PersistentVolumeClaim"],
		backend: state.Resources["LonghornVolume"], class: state.Resources["StorageClass"].Name, exclusiveClass: true,
	}), nil
}

type retainedCSIReferences struct {
	pv, claim, backend benchmarkResource
	class              string
	exclusiveClass     bool
}

func retainedCSIReclaimFences(prefix, run string, refs retainedCSIReferences) []object {
	pv, claim, backend := refs.pv, refs.claim, refs.backend
	quote := strconv.Quote
	class := quote(refs.class)
	workspace := quote(claim.Namespace)
	classMatch := func(root string) string {
		if !refs.exclusiveClass {
			return ""
		}
		return " || (has(" + root + ".spec.storageClassName) && " + root + ".spec.storageClassName == " + class + ")"
	}
	pvRefers := func(root string) string {
		claimMatch := ""
		if !refs.exclusiveClass {
			ref := root + ".spec.claimRef"
			claimMatch = " || (has(" + ref + ") && ((has(" + ref + ".uid) && dyn(" + ref + ").uid == " + quote(claim.UID) +
				") || (has(" + ref + ".namespace) && has(" + ref + ".name) && " + ref + ".namespace == " + workspace +
				" && " + ref + ".name == " + quote(claim.Name) + ")))"
		}
		return "(" + root + ".metadata.name == " + quote(pv.Name) + classMatch(root) + claimMatch + " || (has(" + root + ".spec.csi) && " +
			root + ".spec.csi.volumeHandle == " + quote(backend.Name) + "))"
	}
	claimRefers := func(root string) string {
		return "((request.namespace == " + workspace + " && " + root + ".metadata.name == " + quote(claim.Name) + ")" +
			classMatch(root) + " || (has(" + root + ".spec.volumeName) && " + root + ".spec.volumeName == " + quote(pv.Name) + "))"
	}
	pvInvariant := strings.Join([]string{
		`request.operation == "UPDATE"`,
		"dyn(object.metadata).uid == " + quote(pv.UID),
		"dyn(oldObject.metadata).uid == " + quote(pv.UID),
		"object.metadata.name == " + quote(pv.Name),
		"has(object.spec.csi) && has(oldObject.spec.csi) && object.spec.csi == oldObject.spec.csi",
		`object.spec.csi.driver == "driver.longhorn.io"`,
		"object.spec.csi.volumeHandle == " + quote(backend.Name),
		"has(object.spec.claimRef) && has(oldObject.spec.claimRef) && object.spec.claimRef == oldObject.spec.claimRef",
		"dyn(object.spec.claimRef).uid == " + quote(claim.UID),
		"object.spec.claimRef.name == " + quote(claim.Name),
		"object.spec.claimRef.namespace == " + workspace,
		"object.spec.storageClassName == " + class,
		`(object.spec.persistentVolumeReclaimPolicy == "Delete" || (object.spec.persistentVolumeReclaimPolicy == "Retain" && oldObject.spec.persistentVolumeReclaimPolicy == "Retain"))`,
	}, " && ")
	claimInvariant := strings.Join([]string{
		`request.operation == "UPDATE"`,
		"request.namespace == " + workspace,
		"dyn(object.metadata).uid == " + quote(claim.UID),
		"dyn(oldObject.metadata).uid == " + quote(claim.UID),
		"object.metadata.name == " + quote(claim.Name),
		"object.spec == oldObject.spec",
		"object.spec.storageClassName == " + class,
		"object.spec.volumeName == " + quote(pv.Name),
	}, " && ")
	return []object{
		benchmarkReferencePolicy(prefix+"-pv-"+run, "", "v1", "Cluster",
			[]any{"persistentvolumes", "persistentvolumes/status"}, pvRefers("object")+" || (oldObject != null && "+pvRefers("oldObject")+")", pvInvariant),
		benchmarkReferencePolicy(prefix+"-pvc-"+run, "", "v1", "Namespaced",
			[]any{"persistentvolumeclaims", "persistentvolumeclaims/status"}, claimRefers("object")+" || (oldObject != null && "+claimRefers("oldObject")+")", claimInvariant),
	}
}
