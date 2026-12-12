package main

import (
	"context"
	"errors"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

type prereqs struct {
	fluxRevision string
	rootUID      string
	issuers      map[string]string
}

func (actual prereqs) includes(previous prereqs) bool {
	if actual.fluxRevision != previous.fluxRevision || actual.rootUID != previous.rootUID {
		return false
	}
	for uid, issuer := range previous.issuers {
		if actual.issuers[uid] != issuer {
			return false
		}
	}
	return true
}

func readPrerequisites(ctx context.Context, client dynamic.Interface) (prereqs, error) {
	active, err := protectedOrphan(ctx, client)
	if err != nil {
		return prereqs{}, err
	}
	for _, name := range []string{"originissuers." + originGroup, "clusteroriginissuers." + originGroup} {
		if _, err := client.Resource(crds).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return prereqs{}, errors.New("the retired Origin CA issuer definitions are not confirmed absent")
		}
	}
	if _, err := client.Resource(sources).Namespace(releaseNS).Get(ctx, releaseName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		return prereqs{}, errors.New("the retired chart source is not confirmed absent")
	}
	certs, err := client.Resource(certificates).List(ctx, metav1.ListOptions{})
	if err != nil || len(certs.Items) == 0 || certs.GetContinue() != "" {
		return prereqs{}, errors.New("the production certificate inventory is incomplete")
	}
	for _, cert := range certs.Items {
		group := field(&cert, "spec", "issuerRef", "group")
		kind := field(&cert, "spec", "issuerRef", "kind")
		name := field(&cert, "spec", "issuerRef", "name")
		uid := string(cert.GetUID())
		if uid == "" || active.issuers[uid] != "" || name == "" || group == originGroup || kind == "OriginIssuer" || kind == "ClusterOriginIssuer" || !currentCondition(&cert, "Ready") {
			return prereqs{}, errors.New("a certificate is unready or refers to the retired issuer")
		}
		active.issuers[uid] = strings.Join([]string{cert.GetNamespace(), cert.GetName(), group, kind, name}, ":")
	}
	return active, nil
}

func protectedOrphan(ctx context.Context, client dynamic.Interface) (prereqs, error) {
	root, err := client.Resource(fluxRoots).Namespace("flux-system").Get(ctx, "infrastructure-controllers", metav1.GetOptions{})
	if err != nil || root.GetUID() == "" || !settledFluxResource(root) ||
		field(root, "spec", "sourceRef", "kind") != "OCIRepository" ||
		field(root, "spec", "sourceRef", "name") != "flux-system" {
		return prereqs{}, errors.New("the Flux owner has not settled")
	}
	if namespace := field(root, "spec", "sourceRef", "namespace"); namespace != "" && namespace != "flux-system" {
		return prereqs{}, errors.New("the Flux owner references another source namespace")
	}
	src, err := client.Resource(sources).Namespace("flux-system").Get(ctx, "flux-system", metav1.GetOptions{})
	if err != nil || field(src, "spec", "verify", "provider") != "cosign" || !settledFluxResource(src) || !currentCondition(src, "SourceVerified") {
		return prereqs{}, errors.New("the production source is not current and verified")
	}
	rev := field(root, "status", "lastAppliedRevision")
	if !revision.MatchString(rev) || rev != field(src, "status", "artifact", "revision") ||
		rev != field(root, "status", "lastAttemptedRevision") {
		return prereqs{}, errors.New("the Flux inventory and current attempt do not match the verified artifact")
	}
	entries, ok, err := unstructured.NestedSlice(root.Object, "status", "inventory", "entries")
	if err != nil || !ok || len(entries) == 0 {
		return prereqs{}, errors.New("the Flux owner inventory is unavailable")
	}
	for _, entry := range entries {
		item, ok := entry.(map[string]any)
		id, _ := item["id"].(string)
		if !ok || id == "" || strings.HasPrefix(id, releaseNS+"_"+releaseName+"_") {
			return prereqs{}, errors.New("the controller still has Flux ownership or the inventory is invalid")
		}
	}
	return prereqs{fluxRevision: rev, rootUID: string(root.GetUID()), issuers: map[string]string{}}, nil
}

// An earlier Ready condition can outlive the start of another reconcile.
func settledFluxResource(resource *unstructured.Unstructured) bool {
	generation, _, _ := unstructured.NestedInt64(resource.Object, "status", "observedGeneration")
	suspended, _, _ := unstructured.NestedBool(resource.Object, "spec", "suspend")
	if suspended || generation != resource.GetGeneration() || !currentCondition(resource, "Ready") {
		return false
	}
	conditions, _, err := unstructured.NestedSlice(resource.Object, "status", "conditions")
	if err != nil {
		return false
	}
	for _, condition := range conditions {
		m, ok := condition.(map[string]any)
		if !ok || (m["type"] == "Reconciling" && m["status"] != "False") ||
			(m["type"] == "Ready" && m["status"] != "True") {
			return false
		}
	}
	return true
}

func inactiveController(ctx context.Context, client dynamic.Interface) error {
	controller, err := client.Resource(deployments).Namespace(releaseNS).Get(ctx, releaseName, metav1.GetOptions{})
	if err != nil || controller.GetDeletionTimestamp() != nil ||
		controller.GetLabels()["helm.toolkit.fluxcd.io/name"] != releaseName ||
		controller.GetLabels()["helm.toolkit.fluxcd.io/namespace"] != releaseNS {
		return errors.New("the disabled controller is not the expected Helm-owned deployment")
	}
	replicas, found, err := unstructured.NestedInt64(controller.Object, "spec", "replicas")
	generation, _, _ := unstructured.NestedInt64(controller.Object, "status", "observedGeneration")
	if !found || err != nil || replicas != 0 || generation != controller.GetGeneration() {
		return errors.New("the controller is not confirmed scaled to zero")
	}
	return emptyControllerPods(ctx, client)
}

func emptyControllerPods(ctx context.Context, client dynamic.Interface) error {
	items, err := client.Resource(pods).Namespace(releaseNS).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/instance=" + releaseName,
	})
	if err != nil || len(items.Items) != 0 || items.GetContinue() != "" {
		return errors.New("the Origin CA controller still owns pods or the pod inventory is incomplete")
	}
	return nil
}

func confirmRetirement(ctx context.Context, client dynamic.Interface, before prereqs) error {
	if _, err := client.Resource(deployments).Namespace(releaseNS).Get(ctx, releaseName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		return errors.New("the controller deployment is still present or its absence could not be verified")
	}
	if err := emptyControllerPods(ctx, client); err != nil {
		return err
	}
	after, err := readPrerequisites(ctx, client)
	if err != nil {
		return err
	}
	if !after.includes(before) {
		return errors.New("the serving certificate path changed after orphan retirement")
	}
	return nil
}

func currentCondition(resource *unstructured.Unstructured, name string) bool {
	if resource.GetDeletionTimestamp() != nil || resource.GetGeneration() < 1 {
		return false
	}
	conditions, _, err := unstructured.NestedSlice(resource.Object, "status", "conditions")
	if err != nil {
		return false
	}
	for _, condition := range conditions {
		m, ok := condition.(map[string]any)
		if !ok || m["type"] != name {
			continue
		}
		generation, _, _ := unstructured.NestedInt64(m, "observedGeneration")
		return m["status"] == "True" && generation == resource.GetGeneration()
	}
	return false
}
