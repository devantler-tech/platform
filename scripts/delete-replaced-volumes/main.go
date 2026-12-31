// Command delete-replaced-volumes deletes the old volumes that the move to Longhorn's
// V2 engine left behind (#5582), and the copies its restore tests made. The maintainer
// approved the exact list on 29 December 2026. Deleting them cannot be undone.
//
// It follows "To discard the data" in docs/adr/storage-retention.md. Every volume is
// checked before the first one is changed: a volume that anything mounts or names, or
// that an operator owns, stops the whole run.
//
// The first 21 are gone. This list is the second and last round.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	longhornSystem  = "longhorn-system"
	reclaimPolicy   = "persistentVolumeReclaimPolicy"
	operationWindow = 17 * time.Minute
)

var (
	claims      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes     = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	attachments = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
	longhorn    = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	policies    = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	bindings    = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	// Everything that can mount a claim, now or on its next start.
	workloads = []schema.GroupVersionResource{
		{Version: "v1", Resource: "pods"},
		{Group: "apps", Version: "v1", Resource: "deployments"},
		{Group: "apps", Version: "v1", Resource: "statefulsets"},
		{Group: "apps", Version: "v1", Resource: "daemonsets"},
		{Group: "batch", Version: "v1", Resource: "jobs"},
		{Group: "batch", Version: "v1", Resource: "cronjobs"},
	}
)

// guardName is the admission rule that the finished RustFS copy left behind. It refuses
// every reclaim policy but Retain on the replaced RustFS volume. The live RustFS volume
// keeps its own Retain policy without it.
const guardName = "lh-rustfs-volume-handles-49005297948"

// guard lists the rule's binding and the rule, in the order of their removal.
var guard = []struct {
	resource schema.GroupVersionResource
	uid      types.UID
}{
	{bindings, "c3f411dd-adfa-4cec-9bfb-f8f1dfa67329"},
	{policies, "af671483-057f-43bc-b2b9-dfd18e5d6ca9"},
}

// approved holds the SHA-256 of each volume's name. A name is "pvc-" and the UID of the
// claim it was made for, so it is never used again. The hash keeps the names out of
// this public repository.
var approved = []string{
	"01a2038b8c7fc044926283929de89f8d4e54e94f10940fa10196041dbdc2c6dc",
	"01c08124804a785659d936fe61fe950716616dd9043aa0292d3dbbb8ab08be74",
	"3e284dd9476d5a82b2fa5a7ca8774696dd9d7f51ea1cd51fcae90ee3f74ceaa8",
	"870f3717d08e69ffb418fd3f55b5c80343babb0cd7d8e9bc7a92493bf307b865",
	"8afa7da026454ab143403d5d8ac550ce8933126b7a67f837dfb516aca5f7d4fd",
	"c02ee1d8663522ff935e93cd2d962d44ce250859308250fe88d9a99e1ee3ece6",
	"c2d544647ddba97e63247c07fe0cbb7b03f8abbbb01df0f74d9e24775265a921",
	"c9e60ca349fb51aa7bd30f99036c64edcf52864db5c638135f393ad79ba79170",
	"e354dccc9fc47e81ad9c4b4a48e859ebb9d4f049d85441573b105465fd6886fa",
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "apply" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected delete-replaced-volumes workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationWindow)
	defer cancel()
	deleted, err := discard(ctx, kube, approved, 2*time.Second)
	fmt.Printf("REPLACED_VOLUMES deleted=%d approved=%d\n", deleted, len(approved))
	return err
}

// target is one approved volume that still exists.
type target struct {
	name             string
	namespace, claim string
	claimPresent     bool
}

func label(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// discard deletes the approved volumes one at a time and returns how many it deleted.
func discard(ctx context.Context, kube dynamic.Interface, list []string, poll time.Duration) (int, error) {
	targets, err := find(ctx, kube, list)
	if err != nil {
		return 0, err
	}
	for _, t := range targets {
		if _, err := check(ctx, kube, t.name); err != nil {
			return 0, fmt.Errorf("%.12s: %w", label(t.name), err)
		}
	}
	if len(targets) != 0 {
		if err := removeGuard(ctx, kube); err != nil {
			return 0, err
		}
	}
	for i, t := range targets {
		if err := remove(ctx, kube, t.name, poll); err != nil {
			return i, fmt.Errorf("%.12s: %w", label(t.name), err)
		}
		fmt.Printf("deleted %.12s\n", label(t.name))
	}
	return len(targets), nil
}

// removeGuard removes the leftover rule. A rule of that name with another UID is not the
// one that was reviewed, and is refused before anything changes.
func removeGuard(ctx context.Context, kube dynamic.Interface) error {
	for _, g := range guard {
		current, err := kube.Resource(g.resource).Get(ctx, guardName, metav1.GetOptions{})
		if err == nil && current.GetUID() != g.uid || err != nil && !apierrors.IsNotFound(err) {
			return errors.New("the leftover RustFS rule is unreadable or not the reviewed one")
		}
	}
	for _, g := range guard {
		err := kube.Resource(g.resource).Delete(ctx, guardName, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &g.uid},
		})
		if ignoreNotFound(err) != nil {
			return fmt.Errorf("remove the leftover RustFS rule: %w", err)
		}
	}
	return nil
}

// find returns the approved volumes that still exist. An earlier run may have deleted
// some. Storage that outlived its PersistentVolume is refused: it needs a person.
func find(ctx context.Context, kube dynamic.Interface, list []string) ([]target, error) {
	pvs, err := kube.Resource(volumes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the volumes: %w", err)
	}
	storage, err := kube.Resource(longhorn).Namespace(longhornSystem).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the Longhorn volumes: %w", err)
	}
	if len(pvs.Items) == 0 || len(storage.Items) == 0 {
		return nil, errors.New("the volume lists are empty")
	}
	var found []target
	present := map[string]bool{}
	for i := range pvs.Items {
		if name := pvs.Items[i].GetName(); slices.Contains(list, label(name)) {
			present[name] = true
			found = append(found, target{name: name})
		}
	}
	for i := range storage.Items {
		if name := storage.Items[i].GetName(); slices.Contains(list, label(name)) && !present[name] {
			return nil, fmt.Errorf("%.12s: the storage outlived its PersistentVolume", label(name))
		}
	}
	return found, nil
}

// check reads the volume again and refuses it when anything uses or could use it.
func check(ctx context.Context, kube dynamic.Interface, name string) (target, error) {
	pv, err := kube.Resource(volumes).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return target{}, errors.New("the PersistentVolume is unreadable")
	}
	t := target{name: name, namespace: text(pv, "spec", "claimRef", "namespace"), claim: text(pv, "spec", "claimRef", "name")}
	policy, phase := text(pv, "spec", reclaimPolicy), text(pv, "status", "phase")
	switch {
	case text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "csi", "volumeHandle") != name:
		return t, errors.New("not the Longhorn volume of that name")
	case t.namespace == "" || t.claim == "" || "pvc-"+text(pv, "spec", "claimRef", "uid") != name:
		return t, errors.New("the claim it was made for is unknown")
	case policy != "Retain" && policy != "Delete", phase != "Bound" && phase != "Released":
		return t, errors.New("unexpected reclaim policy or phase")
	}
	storage, err := kube.Resource(longhorn).Namespace(longhornSystem).Get(ctx, name, metav1.GetOptions{})
	if err != nil || text(storage, "status", "state") != "detached" {
		return t, errors.New("the Longhorn volume is not detached")
	}
	attached, err := kube.Resource(attachments).List(ctx, metav1.ListOptions{})
	if err != nil {
		return t, errors.New("the volume attachments are unreadable")
	}
	for i := range attached.Items {
		if text(&attached.Items[i], "spec", "source", "persistentVolumeName") == name {
			return t, errors.New("the volume is attached")
		}
	}
	claim, err := kube.Resource(claims).Namespace(t.namespace).Get(ctx, t.claim, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return t, nil
	}
	if err != nil {
		return t, errors.New("the claim is unreadable")
	}
	// A newer claim can have the old name. It has its own volume and is left alone.
	if "pvc-"+string(claim.GetUID()) != name {
		if text(claim, "spec", "volumeName") == name {
			return t, errors.New("a newer claim uses the volume")
		}
		return t, nil
	}
	t.claimPresent = true
	if len(claim.GetOwnerReferences()) != 0 {
		return t, errors.New("an operator owns the claim")
	}
	for _, resource := range workloads {
		users, err := kube.Resource(resource).Namespace(t.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return t, fmt.Errorf("the %s are unreadable", resource.Resource)
		}
		for i := range users.Items {
			if names(users.Items[i].Object, t.claim) {
				return t, fmt.Errorf("one of the %s names the claim", resource.Resource)
			}
		}
	}
	return t, nil
}

// names reports whether a claimName anywhere in the object is the claim.
func names(value any, claim string) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "claimName" && child == claim || names(child, claim) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, func(child any) bool { return names(child, claim) })
	}
	return false
}

// remove checks the volume once more, deletes its claim, and then lets the CSI
// provisioner delete the volume and its storage.
func remove(ctx context.Context, kube dynamic.Interface, name string, poll time.Duration) error {
	t, err := check(ctx, kube, name)
	if err != nil {
		return err
	}
	if t.claimPresent {
		uid := types.UID(strings.TrimPrefix(name, "pvc-"))
		if err := kube.Resource(claims).Namespace(t.namespace).Delete(ctx, t.claim, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid},
		}); err != nil {
			return fmt.Errorf("delete the claim: %w", err)
		}
	}
	return wait.PollUntilContextTimeout(ctx, poll, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		pv, err := kube.Resource(volumes).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = kube.Resource(longhorn).Namespace(longhornSystem).Get(ctx, name, metav1.GetOptions{})
			return apierrors.IsNotFound(err), ignoreNotFound(err)
		}
		if err != nil {
			return false, err
		}
		if text(pv, "status", "phase") != "Released" || text(pv, "spec", reclaimPolicy) != "Retain" {
			return false, nil
		}
		patch, err := json.Marshal([]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": string(pv.GetUID())},
			{"op": "test", "path": "/spec/claimRef/uid", "value": strings.TrimPrefix(name, "pvc-")},
			{"op": "test", "path": "/spec/" + reclaimPolicy, "value": "Retain"},
			{"op": "replace", "path": "/spec/" + reclaimPolicy, "value": "Delete"},
		})
		if err != nil {
			return false, err
		}
		_, err = kube.Resource(volumes).Patch(ctx, name, types.JSONPatchType, patch, metav1.PatchOptions{})
		if apierrors.IsForbidden(err) {
			return false, nil // The API servers forget a removed rule after a few seconds.
		}
		return false, err
	})
}

func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func text(object *unstructured.Unstructured, path ...string) string {
	value, _, err := unstructured.NestedString(object.Object, path...)
	if err != nil {
		return ""
	}
	return value
}
