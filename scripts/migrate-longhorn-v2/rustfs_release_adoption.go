package main

import (
	"reflect"
	"slices"

	"sigs.k8s.io/yaml"
)

func rustFSReleaseAdoptionChanges(live, desired object, r rustFSCopyRecord) ([]object, error) {
	renderers, original, err := rustFSAdoptionRenderers(desired)
	if err != nil || !rustFSOwnsRecordedPause(live, r) ||
		!reflect.DeepEqual(original, value(live, "spec", "postRenderers")) {
		return nil, errRustFSCopy
	}
	resume, err := rustFSReleaseResumeChanges(live, r.Original.Release, r.Run, r.Source, r.ExplicitHelmSuspend)
	if err != nil {
		return nil, err
	}
	return slices.Insert(resume, 2, object{"op": "replace", "path": "/spec/postRenderers", "value": renderers}), nil
}

func rustFSAdoptionRenderers(desired object) (updated, original []any, err error) {
	if text(desired, "apiVersion") != "helm.toolkit.fluxcd.io/v2" ||
		text(desired, "kind") != "HelmRelease" ||
		text(desired, "metadata", "namespace") != rustFSNamespace ||
		text(desired, "metadata", "name") != rustFSRelease {
		return nil, nil, errRustFSCopy
	}
	renderers, ok := value(desired, "spec", "postRenderers").([]any)
	if !ok || len(renderers) != 1 {
		return nil, nil, errRustFSCopy
	}
	renderer, ok := renderers[0].(object)
	if !ok || len(renderer) != 1 {
		return nil, nil, errRustFSCopy
	}
	kustomize := valueObject(renderer, "kustomize")
	patches, ok := kustomize["patches"].([]any)
	if !ok || len(kustomize) != 1 {
		return nil, nil, errRustFSCopy
	}
	index := -1
	for position, raw := range patches {
		patch, ok := raw.(object)
		if !ok || !rustFSStorageAdoptionPatch(patch) {
			continue
		}
		if index != -1 {
			return nil, nil, errRustFSCopy
		}
		index = position
	}
	if index == -1 {
		return nil, nil, errRustFSCopy
	}
	prior := []any{object{"kustomize": object{"patches": slices.Delete(slices.Clone(patches), index, index+1)}}}
	return renderers, prior, nil
}

func rustFSStorageAdoptionPatch(patch object) bool {
	target := object{"group": "apps", "version": "v1", "kind": "Deployment", "name": rustFSWorkload, "namespace": rustFSNamespace}
	if len(patch) != 2 || !reflect.DeepEqual(valueObject(patch, "target"), target) {
		return false
	}
	var actual object
	if err := yaml.UnmarshalStrict([]byte(text(patch, "patch")), &actual); err != nil {
		return false
	}
	expected := object{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   object{"name": rustFSWorkload},
		"spec": object{
			"strategy": object{"$patch": "replace", "type": "Recreate"},
			"template": object{"spec": object{"volumes": []any{
				object{"name": "data", "persistentVolumeClaim": object{"claimName": rustFSTarget}},
			}}},
		},
	}
	return reflect.DeepEqual(actual, expected)
}
