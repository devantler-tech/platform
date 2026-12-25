// Command prove-tenant-webapp-boundary shows that production confines a tenant
// to WebApps of its own. Every write is a server-side dry run, so the API server
// authorizes and admits each request but stores nothing.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	tenant  = "business-site"
	foreign = "wedding-app"
	// A refusal must come from this policy, not from a schema or name error.
	policy = "restrict-tenant-webapps"
)

var (
	webApps = schema.GroupVersionResource{Group: "kro.run", Version: "v1alpha1", Resource: "webapps"}
	reviews = schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}
	// A changed target breaks both rules, and the policy names the first.
	policyMessages = []string{"WebApps must use their own namespace and name", "cannot be retargeted"}
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "dry-run" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected prove-tenant-webapp-boundary workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return prove(ctx, config)
}

// prove sends every request as the tenant's own Flux account.
func prove(ctx context.Context, config *rest.Config) error {
	config = rest.CopyConfig(config)
	config.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + tenant + ":" + tenant,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + tenant, "system:authenticated"},
	}
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	own := dynamicClient.Resource(webApps).Namespace(tenant)

	// Without an accepted change, the refusals below would prove nothing.
	if err := patch(ctx, own, `{"metadata":{"annotations":{"platform.devantler.tech/boundary-proof":"dry-run"}}}`); err != nil {
		return fmt.Errorf("the tenant cannot change its own WebApp: %w", err)
	}
	fmt.Println("ACCEPTED the tenant changes its own WebApp")

	for _, refusal := range []struct {
		name string
		err  error
	}{
		{"retarget its WebApp to another tenant", patch(ctx, own, `{"spec":{"name":"`+foreign+`"}}`)},
		{"create a WebApp that targets another tenant", create(ctx, own, webApp(tenant, foreign, foreign))},
		{"create a WebApp without a target", create(ctx, own, webApp(tenant, tenant+"-proof", ""))},
	} {
		if err := refusedByPolicy(refusal.err); err != nil {
			return fmt.Errorf("%s: %w", refusal.name, err)
		}
		fmt.Println("REFUSED by policy:", refusal.name)
	}

	err = create(ctx, dynamicClient.Resource(webApps).Namespace(foreign), webApp(foreign, foreign, foreign))
	if err := refusedByAuthorization(err); err != nil {
		return fmt.Errorf("create a WebApp in another tenant's namespace: %w", err)
	}
	fmt.Println("REFUSED by authorization: create a WebApp in another tenant's namespace")

	return verifyAuthority(ctx, dynamicClient.Resource(reviews))
}

// verifyAuthority checks that the WebApp permission brought no broader rights.
func verifyAuthority(ctx context.Context, client dynamic.ResourceInterface) error {
	for _, right := range []struct {
		want                                          bool
		verb, group, resource, subresource, namespace string
	}{
		{true, "update", "kro.run", "webapps", "", tenant},
		{false, "update", "kro.run", "webapps", "", foreign},
		{false, "update", "kro.run", "webapps", "status", tenant},
		{false, "create", "kro.run", "tenants", "", ""},
		{false, "create", "apps", "deployments", "", foreign},
		{false, "get", "", "secrets", "", foreign},
		{false, "create", "", "pods", "exec", foreign},
		{false, "create", "rbac.authorization.k8s.io", "clusterrolebindings", "", ""},
	} {
		name := fmt.Sprintf("%s %s in %q", right.verb, strings.TrimSuffix(right.resource+"/"+right.subresource, "/"), right.namespace)
		review, err := client.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "authorization.k8s.io/v1", "kind": "SelfSubjectAccessReview",
			"spec": map[string]any{"resourceAttributes": map[string]any{
				"verb": right.verb, "group": right.group, "resource": right.resource,
				"subresource": right.subresource, "namespace": right.namespace,
			}},
		}}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("the right to %s is unknown: %w", name, err)
		}
		allowed, found, err := unstructured.NestedBool(review.Object, "status", "allowed")
		problem, _, _ := unstructured.NestedString(review.Object, "status", "evaluationError")
		if err != nil || !found || problem != "" {
			return fmt.Errorf("the right to %s is unknown: %s", name, problem)
		}
		if allowed != right.want {
			return fmt.Errorf("the right to %s is %t, want %t", name, allowed, right.want)
		}
		fmt.Printf("RIGHT %s: %t\n", name, allowed)
	}
	return nil
}

func create(ctx context.Context, client dynamic.ResourceInterface, object *unstructured.Unstructured) error {
	_, err := client.Create(ctx, object, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

func patch(ctx context.Context, client dynamic.ResourceInterface, body string) error {
	_, err := client.Patch(ctx, tenant, types.MergePatchType, []byte(body), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

func webApp(namespace, name, target string) *unstructured.Unstructured {
	spec := map[string]any{"image": "registry.invalid/proof:none", "host": "proof.invalid"}
	if target != "" {
		spec["name"] = target
	}
	object := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	object.SetAPIVersion("kro.run/v1alpha1")
	object.SetKind("WebApp")
	object.SetNamespace(namespace)
	object.SetName(name)
	return object
}

func refusedByPolicy(err error) error {
	if err == nil {
		return errors.New("the API server accepted it")
	}
	for _, message := range policyMessages {
		if strings.Contains(err.Error(), policy) && strings.Contains(err.Error(), message) {
			return nil
		}
	}
	return fmt.Errorf("refused for another reason: %w", err)
}

func refusedByAuthorization(err error) error {
	if err == nil {
		return errors.New("the API server accepted it")
	}
	// Admission refusals can also be Forbidden. Only authorization names the user.
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "cannot create resource") {
		return fmt.Errorf("refused for another reason: %w", err)
	}
	return nil
}
