package main

import "fmt"

func rustFSRepointDeploymentChanges(deployment object, r rustFSCopyRecord) ([]object, error) {
	if !r.valid() || r.Phase != "activation-requested" ||
		!rustFSQuietDeployment(deployment, r.Original, r.Run, r.Source) ||
		value(deployment, "spec", "template", "metadata", "annotations", rustFSCopyOwner) != nil {
		return nil, errRustFSCopy
	}
	strategy := valueObject(deployment, "spec", "strategy")
	if kind := text(strategy, "type"); kind != "RollingUpdate" && kind != "Recreate" {
		return nil, errRustFSCopy
	}
	template := valueObject(deployment, "spec", "template")
	volumes, _ := value(template, "spec", "volumes").([]any)
	for index, raw := range volumes {
		volume, _ := raw.(object)
		if text(volume, "name") != "data" || text(volume, "persistentVolumeClaim", "claimName") != r.Original.Claim.Name {
			continue
		}
		path := fmt.Sprintf("/spec/template/spec/volumes/%d/persistentVolumeClaim/claimName", index)
		return []object{
			{"op": "test", "path": "/spec/replicas", "value": 0},
			{"op": "test", "path": path, "value": r.Original.Claim.Name},
			{"op": "test", "path": "/spec/strategy", "value": strategy},
			{"op": "replace", "path": path, "value": r.Stage.Claim.Name},
			{"op": "replace", "path": "/spec/strategy", "value": object{"type": "Recreate"}},
			{"op": "add", "path": "/spec/template/metadata/annotations", "value": rustFSCopyAnnotations(template, r.Run, r.Source)},
		}, nil
	}
	return nil, errRustFSCopy
}

func rustFSActivationTemplate(deployment object, r rustFSCopyRecord) bool {
	return recoveredNativeObject(deployment, "apps/v1", "Deployment", rustFSNamespace) &&
		benchmarkIdentity(deployment) == r.Original.Deployment &&
		text(deployment, "metadata", "annotations", rustFSCopyOwner) == r.Run+":"+r.Source &&
		text(deployment, "spec", "strategy", "type") == "Recreate" &&
		value(deployment, "spec", "strategy", "rollingUpdate") == nil &&
		text(deployment, "spec", "template", "metadata", "annotations", rustFSCopyOwner) == r.Run+":"+r.Source &&
		rustFSDataMountFor(valueObject(deployment, "spec", "template", "spec"), r.Stage.Claim.Name)
}

func rustFSActivationReplicaSet(rs, deployment object, r rustFSCopyRecord) bool {
	return recoveredNativeObject(rs, "apps/v1", "ReplicaSet", rustFSNamespace) &&
		cnpgOperatorOwner(rs, "Deployment", deployment) &&
		text(rs, "spec", "template", "metadata", "annotations", rustFSCopyOwner) == r.Run+":"+r.Source &&
		rustFSDataMountFor(valueObject(rs, "spec", "template", "spec"), r.Stage.Claim.Name)
}

func rustFSStartV2DeploymentChanges(deployment, rs object, r rustFSCopyRecord) ([]object, error) {
	if !r.valid() || (r.Phase != "activation-requested" && r.Phase != "v2-start-requested") ||
		r.ActivationReplacement != (benchmarkResource{}) || benchmarkIdentity(rs) != r.ActivationReplicaSet ||
		!rustFSActivationTemplate(deployment, r) || !rustFSActivationReplicaSet(rs, deployment, r) {
		return nil, errRustFSCopy
	}
	return rustFSStartDeploymentChanges(deployment, rs)
}

func rustFSStartDeploymentChanges(deployment, rs object) ([]object, error) {
	if value(deployment, "spec", "replicas") != float64(0) ||
		value(deployment, "metadata", "generation") != value(deployment, "status", "observedGeneration") ||
		value(rs, "spec", "replicas") != float64(0) {
		return nil, errRustFSCopy
	}
	for _, field := range []string{"replicas", "readyReplicas", "updatedReplicas", "availableReplicas", "terminatingReplicas"} {
		if !absentOrZero(value(deployment, "status", field)) || !absentOrZero(value(rs, "status", field)) {
			return nil, errRustFSCopy
		}
	}
	return []object{
		{"op": "test", "path": "/spec/replicas", "value": 0},
		{"op": "replace", "path": "/spec/replicas", "value": 1},
	}, nil
}
