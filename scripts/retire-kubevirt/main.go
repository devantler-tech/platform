// Command retire-kubevirt removes the reviewed orphaned KubeVirt API, RBAC, and
// admission objects from production. Run apply mode through the protected workflow.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

var (
	crdResource         = resource("apiextensions.k8s.io", "customresourcedefinitions")
	apiServices         = resource("apiregistration.k8s.io", "apiservices")
	clusterRoles        = resource("rbac.authorization.k8s.io", "clusterroles")
	clusterRoleBindings = resource("rbac.authorization.k8s.io", "clusterrolebindings")
)

var retiredCRDs = []string{
	"migrationpolicies.migrations.kubevirt.io",
	"virtualmachinebackups.backup.kubevirt.io",
	"virtualmachinebackuptrackers.backup.kubevirt.io",
	"virtualmachineclones.clone.kubevirt.io",
	"virtualmachineclusterinstancetypes.instancetype.kubevirt.io",
	"virtualmachineclusterpreferences.instancetype.kubevirt.io",
	"virtualmachineexports.export.kubevirt.io",
	"virtualmachineinstancemigrations.kubevirt.io",
	"virtualmachineinstancepresets.kubevirt.io",
	"virtualmachineinstancereplicasets.kubevirt.io",
	"virtualmachineinstances.kubevirt.io",
	"virtualmachineinstancetypes.instancetype.kubevirt.io",
	"virtualmachinepools.pool.kubevirt.io",
	"virtualmachinepreferences.instancetype.kubevirt.io",
	"virtualmachinerestores.snapshot.kubevirt.io",
	"virtualmachines.kubevirt.io",
	"virtualmachinesnapshotcontents.snapshot.kubevirt.io",
	"virtualmachinesnapshots.snapshot.kubevirt.io",
}

var retiredRoles = []string{
	"instancetype.kubevirt.io:view", "kubevirt-apiserver", "kubevirt-controller",
	"kubevirt-exportproxy", "kubevirt-handler", "kubevirt-synchronization-controller",
	"kubevirt.io:admin", "kubevirt.io:default", "kubevirt.io:edit", "kubevirt.io:migrate", "kubevirt.io:view",
}

var retiredBindings = []string{
	"instancetype.kubevirt.io:view", "kubevirt-apiserver", "kubevirt-apiserver-auth-delegator",
	"kubevirt-controller", "kubevirt-exportproxy", "kubevirt-handler",
	"kubevirt-synchronization-controller", "kubevirt.io:default",
}

type candidate struct {
	resource schema.GroupVersionResource
	object   unstructured.Unstructured
}

func resource(group, plural string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: group, Version: "v1", Resource: plural}
}

func virtName(value string) bool {
	return value == "cdi" || strings.HasPrefix(value, "cdi-") ||
		strings.Contains(value, "kubevirt") || strings.HasPrefix(value, "virt-")
}

func marked(object unstructured.Unstructured) bool {
	if virtName(object.GetName()) || virtName(object.GetNamespace()) {
		return true
	}
	for _, values := range []map[string]string{object.GetLabels(), object.GetAnnotations()} {
		for key, value := range values {
			if virtName(key) || virtName(value) {
				return true
			}
		}
	}
	for _, owner := range object.GetOwnerReferences() {
		if virtName(owner.APIVersion) {
			return true
		}
	}
	return false
}

func operatorOwned(object unstructured.Unstructured) bool {
	labels := object.GetLabels()
	_, legacyLabel := labels["kubevirt.io"]
	return labels["app.kubernetes.io/managed-by"] == "virt-operator" &&
		labels["app.kubernetes.io/component"] == "kubevirt" && legacyLabel &&
		len(object.GetOwnerReferences()) == 0
}

func readComplete(ctx context.Context, client dynamic.Interface, gvr schema.GroupVersionResource) ([]unstructured.Unstructured, error) {
	var items []unstructured.Unstructured
	options := metav1.ListOptions{Limit: 200}
	for {
		page, err := client.Resource(gvr).List(ctx, options)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", gvr, err)
		}
		items = append(items, page.Items...)
		next := page.GetContinue()
		if next == "" {
			return items, nil
		}
		if next == options.Continue {
			return nil, fmt.Errorf("list %s repeated a continuation token", gvr)
		}
		options.Continue = next
	}
}

func checkInstances(ctx context.Context, client dynamic.Interface, crd unstructured.Unstructured) error {
	plural, group, ok := strings.Cut(crd.GetName(), ".")
	if !ok {
		return fmt.Errorf("invalid CRD name %q", crd.GetName())
	}
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil {
		return err
	}
	var storageVersion string
	for _, version := range versions {
		fields, ok := version.(map[string]any)
		if !ok {
			return fmt.Errorf("%s has invalid version metadata", crd.GetName())
		}
		if fields["storage"] == true && fields["served"] == true {
			if storageVersion != "" {
				return fmt.Errorf("%s has multiple storage versions", crd.GetName())
			}
			storageVersion, _ = fields["name"].(string)
		}
	}
	if storageVersion == "" {
		return fmt.Errorf("%s has no served storage version", crd.GetName())
	}
	items, err := readComplete(ctx, client, schema.GroupVersionResource{Group: group, Version: storageVersion, Resource: plural})
	if err != nil {
		return err
	}
	for _, item := range items {
		if !defaultProfile(plural, item) {
			return fmt.Errorf("refusing to delete %s: non-default object %s/%s exists", crd.GetName(), item.GetNamespace(), item.GetName())
		}
	}
	return nil
}

func defaultProfile(plural string, item unstructured.Unstructured) bool {
	expected, known := stockProfileSpecs[plural+"/"+item.GetName()]
	if !known || item.GetNamespace() != "" || len(item.GetOwnerReferences()) != 0 || len(item.GetFinalizers()) != 0 {
		return false
	}
	labels := item.GetLabels()
	if labels["app.kubernetes.io/managed-by"] != "virt-operator" ||
		labels["app.kubernetes.io/component"] != "kubevirt" ||
		labels["instancetype.kubevirt.io/common-instancetypes-version"] != "v1.6.0" ||
		labels["instancetype.kubevirt.io/vendor"] != "kubevirt.io" {
		return false
	}
	spec, err := json.Marshal(item.Object["spec"])
	return err == nil && fmt.Sprintf("%x", sha256.Sum256(spec)) == expected
}

func knownBinding(object unstructured.Unstructured) bool {
	roleRef, _, _ := unstructured.NestedString(object.Object, "roleRef", "name")
	if virtName(roleRef) {
		return true
	}
	subjects, _, _ := unstructured.NestedSlice(object.Object, "subjects")
	for _, subject := range subjects {
		fields, ok := subject.(map[string]any)
		if ok {
			name, _ := fields["name"].(string)
			namespace, _ := fields["namespace"].(string)
			if virtName(name) || virtName(namespace) {
				return true
			}
		}
	}
	return false
}

func apiRegistration(object unstructured.Unstructured) (related, autoLocal bool) {
	group, _, _ := unstructured.NestedString(object.Object, "spec", "group")
	related = virtName(group) || marked(object)
	service, present, _ := unstructured.NestedFieldNoCopy(object.Object, "spec", "service")
	return related, (!present || service == nil) &&
		object.GetLabels()["kube-aggregator.kubernetes.io/automanaged"] == "true"
}

func referencesVMStorage(object unstructured.Unstructured) bool {
	for _, path := range [][]string{{"spec", "dataSource", "apiGroup"}, {"spec", "dataSourceRef", "apiGroup"}, {"spec", "claimRef", "namespace"}} {
		value, _, _ := unstructured.NestedString(object.Object, path...)
		if virtName(value) {
			return true
		}
	}
	return false
}

func guardLiveDependencies(ctx context.Context, client dynamic.Interface) error {
	for _, gvr := range []schema.GroupVersionResource{
		resource("", "namespaces"), resource("", "pods"), resource("", "nodes"),
		resource("", "services"), resource("apps", "deployments"),
		resource("apps", "daemonsets"), resource("apps", "statefulsets"),
		resource("", "persistentvolumeclaims"), resource("", "persistentvolumes"),
		resource("snapshot.storage.k8s.io", "volumesnapshots"),
		resource("snapshot.storage.k8s.io", "volumesnapshotcontents"),
		resource("rbac.authorization.k8s.io", "rolebindings"),
		resource("admissionregistration.k8s.io", "validatingwebhookconfigurations"),
		resource("admissionregistration.k8s.io", "mutatingwebhookconfigurations"),
	} {
		items, err := readComplete(ctx, client, gvr)
		if err != nil {
			return err
		}
		for _, item := range items {
			if marked(item) || referencesVMStorage(item) ||
				(gvr.Resource == "rolebindings" && knownBinding(item)) {
				return fmt.Errorf("unexpected related %s %s/%s", gvr.Resource, item.GetNamespace(), item.GetName())
			}
		}
	}
	registrations, err := readComplete(ctx, client, apiServices)
	if err != nil {
		return err
	}
	for _, registration := range registrations {
		if related, auto := apiRegistration(registration); related && !auto {
			return fmt.Errorf("unexpected non-local APIService %s", registration.GetName())
		}
	}
	return nil
}

func plan(ctx context.Context, client dynamic.Interface) ([]candidate, error) {
	if err := guardLiveDependencies(ctx, client); err != nil {
		return nil, err
	}
	var result []candidate
	for _, layer := range []struct {
		gvr   schema.GroupVersionResource
		names []string
	}{
		{clusterRoleBindings, retiredBindings}, {clusterRoles, retiredRoles}, {crdResource, retiredCRDs},
	} {
		items, err := readComplete(ctx, client, layer.gvr)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			related := marked(item) || (layer.gvr == clusterRoleBindings && knownBinding(item))
			if !related {
				continue
			}
			if !slices.Contains(layer.names, item.GetName()) || !operatorOwned(item) ||
				item.GetUID() == "" || item.GetResourceVersion() == "" {
				return nil, fmt.Errorf("unexpected %s %s", layer.gvr.Resource, item.GetName())
			}
			if layer.gvr == crdResource {
				if err := checkInstances(ctx, client, item); err != nil {
					return nil, err
				}
			}
			result = append(result, candidate{layer.gvr, item})
		}
	}
	return result, nil
}

func deleteCandidates(ctx context.Context, client dynamic.Interface, objects []candidate) error {
	for _, item := range objects {
		if item.resource == crdResource {
			if err := checkInstances(ctx, client, item.object); err != nil {
				return err
			}
		}
		uid := item.object.GetUID()
		version := item.object.GetResourceVersion()
		err := client.Resource(item.resource).Delete(ctx, item.object.GetName(), metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s %s: %w", item.resource.Resource, item.object.GetName(), err)
		}
	}
	for _, item := range objects {
		err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := client.Resource(item.resource).Get(ctx, item.object.GetName(), metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		})
		if err != nil {
			return fmt.Errorf("wait for deletion of %s: %w", item.object.GetName(), err)
		}
	}
	return nil
}

func retire(ctx context.Context, client dynamic.Interface, apply bool) error {
	objects, err := plan(ctx, client)
	if err != nil {
		return err
	}
	admission, err := planAdmission(ctx, client)
	if err != nil {
		return err
	}
	log.Printf("preflight found %d reviewed orphaned CRDs and RBAC objects and %d admission objects", len(objects), len(admission))
	if !apply {
		return nil
	}
	if err := deleteCandidates(ctx, client, objects); err != nil {
		return err
	}
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		registrations, err := readComplete(ctx, client, apiServices)
		if err != nil {
			return false, err
		}
		for _, registration := range registrations {
			if related, _ := apiRegistration(registration); related {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("wait for KubeVirt API discovery to clear: %w", err)
	}
	remaining, err := plan(ctx, client)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("%d orphaned objects remain", len(remaining))
	}
	// Remove admission only after the handler's RBAC is gone. Wait for the
	// binding to disappear before deleting its policy.
	for i := range admission {
		current, err := planAdmission(ctx, client)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(admission[i:], current, func(before, after candidate) bool {
			return before.resource == after.resource && before.object.GetUID() == after.object.GetUID()
		}) {
			return fmt.Errorf("KubeVirt admission inventory changed since preflight")
		}
		if err := deleteCandidates(ctx, client, current[:1]); err != nil {
			return err
		}
	}
	admissionRemaining, err := planAdmission(ctx, client)
	if err != nil {
		return err
	}
	if len(admissionRemaining) != 0 {
		return fmt.Errorf("%d orphaned admission objects remain", len(admissionRemaining))
	}
	log.Print("KubeVirt CRDs, RBAC objects, API registrations, and admission objects have cleared")
	return nil
}

func main() {
	if len(os.Args) != 2 || (os.Args[1] != "apply" && os.Args[1] != "check") {
		log.Fatal("usage: retire-kubevirt check|apply")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		log.Fatal(err)
	}
	config.Timeout = 15 * time.Second
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if err := retire(ctx, client, os.Args[1] == "apply"); err != nil {
		log.Fatal(err)
	}
}
