package main

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// domainRemoved refuses a stale attachment even after the project namespace
// has gone. Flux removes these from the shared entrance, never this tool.
func (o offboarding) domainRemoved(ctx context.Context, project string) error {
	name := "hosted-" + project
	const gateway = "gateway.networking.k8s.io"
	for _, target := range []struct{ group, version, resource, namespace, name string }{
		{gateway, "v1", "listenersets", project, "hosted-domain"},
		{gateway, "v1", "httproutes", project, "hosted-domain"},
		{gateway, "v1", "httproutes", "kube-system", name},
		{gateway, "v1", "referencegrants", "kube-system", name},
		{"cert-manager.io", "v1", "certificates", "kube-system", name},
		{"cert-manager.io", "v1", "issuers", "kube-system", name},
		{"batch", "v1", "cronjobs", "kube-system", name},
		{"cilium.io", "v2", "ciliumnetworkpolicies", "kube-system", name},
		{"cilium.io", "v2", "ciliumnetworkpolicies", "cert-manager", name},
	} {
		resource := schema.GroupVersionResource{Group: target.group, Version: target.version, Resource: target.resource}
		_, err := o.kube.Resource(resource).Namespace(target.namespace).Get(ctx, target.name, metav1.GetOptions{})
		if err == nil {
			return fmt.Errorf("hosted domain still present: %s %s/%s", target.resource, target.namespace, target.name)
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check hosted domain %s: %w", target.resource, err)
		}
	}

	// Cilium names its own copy. Identify it by the labels Cilium uses to
	// track the original, without printing any Secret contents.
	const owner = "secretsync.cilium.io/owning-secret-"
	copies, err := o.kube.Resource(secrets).Namespace("cilium-secrets").List(ctx, metav1.ListOptions{
		LabelSelector: owner + "namespace=kube-system," + owner + "name=" + name,
	})
	if err != nil {
		return fmt.Errorf("check hosted domain certificate copies: %w", err)
	}
	for _, copy := range copies.Items {
		if labels := copy.GetLabels(); labels[owner+"name"] == name && labels[owner+"namespace"] == "kube-system" {
			return fmt.Errorf("the hosted domain certificate for %s still has a copy in cilium-secrets", project)
		}
	}
	return nil
}

// domainCertificate finds the TLS Secret of the project's domain. cert-manager keeps it
// when its Certificate goes, and nothing else would ever name it again.
func (o offboarding) domainCertificate(ctx context.Context, project string) (*unstructured.Unstructured, error) {
	name := "hosted-" + project
	secret, err := o.kube.Resource(secrets).Namespace("kube-system").Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check the certificate of the hosted domain: %w", err)
	}
	if secret.GetAnnotations()["cert-manager.io/certificate-name"] != name {
		return nil, errors.New("the Secret kube-system/" + name + " is not the certificate of the project's domain")
	}
	return secret, nil
}
