package main

import (
	"fmt"
	"maps"
)

const rustFSOriginalRestoreOwner = "storage.platform.devantler.tech/rustfs-original-restore"

func rustFSRestoredOriginalTemplate(dep object, r rustFSCopyRecord) bool {
	return recoveredNativeObject(dep, "apps/v1", "Deployment", rustFSNamespace) &&
		benchmarkIdentity(dep) == r.Original.Deployment &&
		text(dep, "metadata", "annotations", rustFSCopyOwner) == r.Run+":"+r.Source &&
		text(dep, "spec", "strategy", "type") == "Recreate" &&
		value(dep, "spec", "strategy", "rollingUpdate") == nil &&
		rustFSOriginalRestorePodTemplate(dep, r)
}

func rustFSOriginalRestorePodTemplate(controller object, r rustFSCopyRecord) bool {
	return text(controller, "spec", "template", "metadata", "annotations", rustFSOriginalRestoreOwner) == r.Run+":"+r.Source &&
		rustFSDataMount(valueObject(controller, "spec", "template", "spec"))
}

func rustFSCanRestoreStoppedOriginal(r rustFSCopyRecord) bool {
	if r.ActivationReplacement != (benchmarkResource{}) {
		return false
	}
	return r.valid() && (r.Phase == "source-stop-requested" || r.Exited > 0 && rustFSStoppedBeforeV2(r.Phase))
}

func rustFSStoppedBeforeV2(phase string) bool {
	switch phase {
	case "source-stopped", "copy-requested", "copy-verified", "activation-requested":
		return true
	}
	return false
}

type rustFSOriginalRestore struct {
	Requested                    bool
	ReplicaSet, VerifiedPod, Pod benchmarkResource
	Fence                        benchmarkFenceReceipt
}

func (restore rustFSOriginalRestore) valid(phase string, exited int64) bool {
	var zero benchmarkResource
	if !restore.Requested {
		return restore == (rustFSOriginalRestore{})
	}
	if !rustFSStoppedBeforeV2(phase) || exited == 0 {
		return false
	}
	if restore.ReplicaSet == zero {
		return restore.VerifiedPod == zero && restore.Pod == zero && restore.Fence == (benchmarkFenceReceipt{})
	}
	if !stageResourceMatches(restore.ReplicaSet, restore.ReplicaSet.Name, rustFSNamespace) ||
		(restore.Fence.PolicyUID != "" && !isolationUID.MatchString(restore.Fence.PolicyUID)) ||
		(restore.Fence.BindingUID != "" && (!isolationUID.MatchString(restore.Fence.BindingUID) ||
			restore.Fence.PolicyUID == "" || restore.Fence.BindingUID == restore.Fence.PolicyUID)) {
		return false
	}
	if restore.VerifiedPod == zero {
		return restore.Pod == zero
	}
	return restore.Fence.BindingUID != "" && stageResourceMatches(restore.VerifiedPod, restore.VerifiedPod.Name, rustFSNamespace) &&
		(restore.Pod == zero || stageResourceMatches(restore.Pod, restore.Pod.Name, rustFSNamespace))
}

func (restore rustFSOriginalRestore) accepts(next rustFSOriginalRestore) bool {
	var zero benchmarkResource
	wanted := restore
	switch {
	case !restore.Requested:
		wanted.Requested = true
	case restore.ReplicaSet == zero:
		wanted.ReplicaSet = next.ReplicaSet
	case restore.Fence.BindingUID == "":
		if !extendRustFSCopyFence(restore.Fence, next.Fence) {
			return false
		}
		wanted.Fence = next.Fence
	case restore.VerifiedPod == zero:
		wanted.VerifiedPod = next.VerifiedPod
	case restore.Pod == zero:
		wanted.Pod = next.Pod
	default:
		return false
	}
	return wanted == next && next != restore
}

func rustFSOriginalRestoreTemplateChanges(deployment object, r rustFSCopyRecord) ([]object, error) {
	if !rustFSCanRestoreStoppedOriginal(r) || !recoveredNativeObject(deployment, "apps/v1", "Deployment", rustFSNamespace) ||
		benchmarkIdentity(deployment) != r.Original.Deployment ||
		value(deployment, "spec", "replicas") != float64(0) ||
		value(deployment, "metadata", "generation") != value(deployment, "status", "observedGeneration") ||
		text(deployment, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
		return nil, errRustFSCopy
	}
	for _, field := range []string{"replicas", "readyReplicas", "updatedReplicas", "availableReplicas", "terminatingReplicas"} {
		if !absentOrZero(value(deployment, "status", field)) {
			return nil, errRustFSCopy
		}
	}
	template := valueObject(deployment, "spec", "template")
	annotation := value(template, "metadata", "annotations", rustFSOriginalRestoreOwner)
	if annotation != nil && annotation != r.Run+":"+r.Source {
		return nil, errRustFSCopy
	}
	spec := valueObject(template, "spec")
	claim := r.Original.Claim.Name
	if !rustFSDataMountFor(spec, claim) {
		if !rustFSActivationTemplate(deployment, r) {
			return nil, errRustFSCopy
		}
		claim = r.Stage.Claim.Name
	}
	volumes, _ := value(spec, "volumes").([]any)
	for index, raw := range volumes {
		volume, _ := raw.(object)
		if text(volume, "name") != "data" || text(volume, "persistentVolumeClaim", "claimName") != claim {
			continue
		}
		path := fmt.Sprintf("/spec/template/spec/volumes/%d/persistentVolumeClaim/claimName", index)
		annotations := maps.Clone(valueObject(template, "metadata", "annotations"))
		if annotations == nil {
			annotations = object{}
		}
		delete(annotations, rustFSCopyOwner)
		annotations[rustFSOriginalRestoreOwner] = r.Run + ":" + r.Source
		return []object{
			{"op": "test", "path": "/spec/replicas", "value": 0},
			{"op": "test", "path": path, "value": claim},
			{"op": "replace", "path": path, "value": r.Original.Claim.Name},
			{"op": "add", "path": "/spec/strategy", "value": object{"type": "Recreate"}},
			{"op": "add", "path": "/spec/template/metadata/annotations", "value": annotations},
		}, nil
	}
	return nil, errRustFSCopy
}
