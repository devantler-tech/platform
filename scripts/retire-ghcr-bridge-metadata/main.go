// Command retire-ghcr-bridge-metadata removes metadata belonging to the retired GHCR pull bridge.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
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
	operation        = "retire-ghcr-bridge-metadata"
	workflow         = "devantler-tech/platform/.github/workflows/" + operation + ".yaml@refs/heads/main"
	leaseName        = "ghcr-auth-refresh"
	annotationPrefix = "platform.devantler.tech/ghcr-pull-"
)

var (
	nodesResource  = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	leasesResource = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}
	bridgeRetired  = time.Date(2026, 11, 15, 11, 20, 36, 0, time.UTC)
	retiredKeys    = [...]string{
		annotationPrefix + "verified-image-v2",
		annotationPrefix + "verified-node-uid-v2",
		annotationPrefix + "verified-revision-v2",
	}
)

type patchOperation struct {
	Operation string  `json:"op"`
	Path      string  `json:"path"`
	Value     *string `json:"value,omitempty"`
}

type nodePatch struct {
	name string
	body []byte
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	path := os.Getenv("KUBECONFIG")
	if len(os.Args) != 1 || path == "" || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("PROD_OPERATION") != operation || os.Getenv("PROD_OPERATION_CONFIRM") != operation {
		return errors.New("bridge cleanup requires its protected first-attempt dispatch")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	config.Timeout = 15 * time.Second
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("production Kubernetes transport unavailable")
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client, err := dynamic.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return errors.New("production Kubernetes client unavailable")
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signalCtx, 3*time.Minute)
	defer cancel()
	return retire(ctx, client)
}

func retire(ctx context.Context, client dynamic.Interface) error {
	leases := client.Resource(leasesResource).Namespace("flux-system")
	lease, err := leases.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("read retired lease: %w", err)
	}
	leaseExists := err == nil
	if leaseExists && !isRetiredLease(lease) {
		return errors.New("refresh lease has unexpected metadata or is still held")
	}

	nodes := client.Resource(nodesResource)
	patches, err := planPatches(ctx, nodes)
	if err != nil {
		return err
	}
	for _, patch := range patches {
		if _, err := nodes.Patch(ctx, patch.name, types.JSONPatchType, patch.body, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("remove retired annotations: %w", err)
		}
	}
	remaining, err := planPatches(ctx, nodes)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("retired annotations remain after cleanup")
	}
	if leaseExists {
		uid, version := lease.GetUID(), lease.GetResourceVersion()
		err := leases.Delete(ctx, leaseName, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("remove retired lease: %w", err)
		}
	}
	if _, err := leases.Get(ctx, leaseName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		return errors.New("could not verify absence of the retired lease")
	}
	fmt.Printf("Verified retired bridge metadata absent. Nodes patched: %d. Lease present before cleanup: %t.\n", len(patches), leaseExists)
	return nil
}

func isRetiredLease(lease *unstructured.Unstructured) bool {
	duration, _, durationErr := unstructured.NestedInt64(lease.Object, "spec", "leaseDurationSeconds")
	holder, _, holderErr := unstructured.NestedString(lease.Object, "spec", "holderIdentity")
	renew, _, renewErr := unstructured.NestedString(lease.Object, "spec", "renewTime")
	renewedAt, timeErr := time.Parse(time.RFC3339Nano, renew)
	createdAt := lease.GetCreationTimestamp().Time
	return durationErr == nil && holderErr == nil && renewErr == nil && timeErr == nil &&
		duration == 1 && holder == "" && !createdAt.IsZero() &&
		!renewedAt.Before(createdAt) && renewedAt.Before(bridgeRetired) &&
		lease.GetUID() != "" && lease.GetResourceVersion() != "" &&
		lease.GetDeletionTimestamp() == nil && len(lease.GetOwnerReferences()) == 0 && len(lease.GetFinalizers()) == 0
}

func planPatches(ctx context.Context, nodes dynamic.ResourceInterface) ([]nodePatch, error) {
	list, err := nodes.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("read node inventory: %w", err)
	}
	if list.GetContinue() != "" || len(list.Items) == 0 {
		return nil, errors.New("node inventory is incomplete")
	}
	var patches []nodePatch
	for _, node := range list.Items {
		annotations := node.GetAnnotations()
		for key := range annotations {
			if strings.HasPrefix(key, annotationPrefix) && !slices.Contains(retiredKeys[:], key) {
				return nil, errors.New("node has an unrecognized pull-bridge annotation")
			}
		}

		uid := string(node.GetUID())
		if node.GetName() == "" || uid == "" {
			return nil, errors.New("node inventory has incomplete identity")
		}
		tests := []patchOperation{{Operation: "test", Path: "/metadata/uid", Value: &uid}}
		var removals []patchOperation
		for _, key := range retiredKeys {
			if value, found := annotations[key]; found {
				path := "/metadata/annotations/" + strings.ReplaceAll(key, "/", "~1")
				tests = append(tests, patchOperation{Operation: "test", Path: path, Value: &value})
				removals = append(removals, patchOperation{Operation: "remove", Path: path})
			}
		}
		if len(removals) == 0 {
			continue
		}
		body, err := json.Marshal(append(tests, removals...))
		if err != nil {
			return nil, err
		}
		patches = append(patches, nodePatch{name: node.GetName(), body: body})
	}
	return patches, nil
}
