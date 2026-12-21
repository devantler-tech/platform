package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const retiredAdmissionPolicy = "kubevirt-node-restriction-policy"

var (
	validatingPolicies       = resource("admissionregistration.k8s.io", "validatingadmissionpolicies")
	validatingPolicyBindings = resource("admissionregistration.k8s.io", "validatingadmissionpolicybindings")
)

func planAdmission(ctx context.Context, client dynamic.Interface) ([]candidate, error) {
	// Match the v1.8.0 operator's specs with Kubernetes API defaults applied.
	// The policy only matches requests from the retired virt-handler identity.
	var result []candidate
	for _, layer := range []struct {
		resource schema.GroupVersionResource
		name     string
		specHash string
	}{
		{validatingPolicyBindings, "kubevirt-node-restriction-binding", "e573f6591cbdc6192a1690b26168991abe7f519f355281811d2b5d0e929fb347"},
		{validatingPolicies, retiredAdmissionPolicy, "a88a298ae7631818c6042dcb3be1f999c5af4fc1871c75e940a44c8b1d551691"},
	} {
		items, err := readComplete(ctx, client, layer.resource)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			policy, _, _ := unstructured.NestedString(item.Object, "spec", "policyName")
			if !marked(item) && policy != retiredAdmissionPolicy {
				continue
			}
			if item.GetName() != layer.name || !stockAdmissionObject(item, layer.specHash) {
				return nil, fmt.Errorf("unexpected %s %s", layer.resource.Resource, item.GetName())
			}
			result = append(result, candidate{layer.resource, item})
		}
	}
	return result, nil
}

func stockAdmissionObject(item unstructured.Unstructured, expectedHash string) bool {
	labels := item.GetLabels()
	if labels["app.kubernetes.io/managed-by"] != "virt-operator" ||
		labels["app.kubernetes.io/component"] != "kubevirt" ||
		item.GetAnnotations()["kubevirt.io/install-strategy-version"] != "v1.8.0" ||
		len(item.GetOwnerReferences()) != 0 || len(item.GetFinalizers()) != 0 ||
		item.GetDeletionTimestamp() != nil || item.GetUID() == "" || item.GetResourceVersion() == "" {
		return false
	}
	spec, found, err := unstructured.NestedMap(item.Object, "spec")
	if err != nil || !found {
		return false
	}
	encoded, err := json.Marshal(spec)
	return err == nil && fmt.Sprintf("%x", sha256.Sum256(encoded)) == expectedHash
}
