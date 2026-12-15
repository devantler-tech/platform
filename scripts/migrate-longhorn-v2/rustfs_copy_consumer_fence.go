package main

import (
	"strconv"
	"strings"
)

const rustFSCopyConsumerMessage = "The RustFS migration claims are reserved for the owned storage copy."

func rustFSStorageConsumerMatch(original, destination string) string {
	refers := func(root string) string {
		return "has(" + root + ".spec.volumes) && " + root +
			".spec.volumes.exists(v, has(v.persistentVolumeClaim) && (v.persistentVolumeClaim.claimName == " +
			strconv.Quote(original) + " || v.persistentVolumeClaim.claimName == " + strconv.Quote(destination) + "))"
	}
	return "request.namespace == " + strconv.Quote(rustFSNamespace) + " && ((" + refers("object") +
		") || (oldObject != null && " + refers("oldObject") + "))"
}

func rustFSCopyConsumerFence(r rustFSCopyRecord) (object, error) {
	copyPod, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if !r.valid() || err != nil {
		return nil, errRustFSCopy
	}
	quote := strconv.Quote
	match := rustFSStorageConsumerMatch(r.Original.Claim.Name, r.Stage.Claim.Name)
	existing := strings.Join([]string{
		`request.operation == "UPDATE"`,
		"dyn(oldObject.metadata).uid == " + quote(r.Original.Pod.UID),
		"dyn(object.metadata).uid == " + quote(r.Original.Pod.UID),
		"object.spec == oldObject.spec",
	}, " && ")
	worker := strings.Join([]string{
		"object.metadata.name == " + quote(text(copyPod, "metadata", "name")),
		"has(object.metadata.annotations) && " + quote(rustFSCopyOwner) + " in object.metadata.annotations",
		"object.metadata.annotations[" + quote(rustFSCopyOwner) + "] == " + quote(r.Run+":"+r.Source),
		"has(object.spec.automountServiceAccountToken) && !object.spec.automountServiceAccountToken",
		"has(object.spec.hostUsers) && !object.spec.hostUsers",
		"(!has(object.spec.initContainers) || object.spec.initContainers.size() == 0)",
		"(!has(object.spec.ephemeralContainers) || object.spec.ephemeralContainers.size() == 0)",
		"object.spec.containers.size() == 1 && object.spec.containers[0].image == " + quote(fleetDMMySQLImage),
		"object.spec.containers[0].command == ['/bin/bash', '-c', " + quote(rustFSCopyScript) + "]",
		"(!has(object.spec.containers[0].args) || object.spec.containers[0].args.size() == 0 || " +
			"object.spec.containers[0].args == ['rustfs-copy', 'retry-staged-copy'])",
		"(!has(object.spec.containers[0].env) || object.spec.containers[0].env.size() == 0)",
		"(!has(object.spec.containers[0].envFrom) || object.spec.containers[0].envFrom.size() == 0)",
		"object.spec.volumes.size() == 2",
		"object.spec.volumes.exists(v, v.name == 'source' && has(v.persistentVolumeClaim) && " +
			"v.persistentVolumeClaim.claimName == " + quote(r.Original.Claim.Name) +
			" && has(v.persistentVolumeClaim.readOnly) && v.persistentVolumeClaim.readOnly)",
		"object.spec.volumes.exists(v, v.name == 'destination' && has(v.persistentVolumeClaim) && " +
			"v.persistentVolumeClaim.claimName == " + quote(r.Stage.Claim.Name) +
			" && (!has(v.persistentVolumeClaim.readOnly) || !v.persistentVolumeClaim.readOnly))",
	}, " && ")
	policy := benchmarkReferencePolicy("lh-rustfs-copy-consumers-"+r.Run, "", "v1", "Namespaced", []any{"pods"},
		match, "("+existing+") || ("+worker+")")
	spec := valueObject(policy, "spec")
	value(spec, "matchConditions").([]any)[0].(object)["name"] = "references-rustfs-copy-claims"
	value(spec, "validations").([]any)[0].(object)["message"] = rustFSCopyConsumerMessage
	return policy, nil
}
