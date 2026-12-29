// Command delete-replaced-volumes deletes the old volumes that the move to Longhorn's
// V2 engine left behind (#5582), and the copies its restore tests made. The maintainer
// approved the exact list on 29 December 2026. Deleting them cannot be undone.
//
// It follows "To discard the data" in docs/adr/storage-retention.md. Every volume is
// checked before the first one is changed: a volume that anything mounts or names, or
// that an operator owns, stops the whole run.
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

// approved holds the SHA-256 of each volume's name. A name is "pvc-" and the UID of the
// claim it was made for, so it is never used again. The hash keeps the names out of
// this public repository.
var approved = []string{
	"01c08124804a785659d936fe61fe950716616dd9043aa0292d3dbbb8ab08be74",
	"291db636ec071f7f24a399986987d85fd23f83c0506575167db85c7ce657d3f2",
	"2f98e2bfe8addaf6f71ecdb277ac21df43361304c0f9342c4fce8106d2e7cd62",
	"34e50c85c47f0abbd78308c9b8496f34da69829704a365679498e2df271112e6",
	"465eba2223df381c89444804e2744c9d0a14ecbd472b69d0e54b82d236394f4f",
	"4ab4b6ab0eb3792061e9c5b8d485c3550624850731ecdcf97662d9286fab0e90",
	"53b47817e4d16da257fed357295a0634b1fdef66d58ac32ff9f02d5b935bf19d",
	"57320a2f79c8cad6535963aedb6c2cb8a762a498bd6ebdf4b62ec19953050fc5",
	"5ce7d87b0a95566fda664e5ecd9c99b0177f0a85fa1eaf267954e8c529ab168d",
	"797985659a96e950deb57074228b4fa6baea46855929a49259fd7fa0f9de4e21",
	"80199e0d7b4c1212a0ce89200adb484785cb01c5452bd5c1ee30697ca2f9f720",
	"82c8abbf55b7218f9947e8253d4f2bac60c477c6a275e4e095b1f08f6cd25cb2",
	"97ed90169840142f05123ea2929c77e99b5b5fd209d291c0b64fc1f392741956",
	"99932ff18b31065ac57ce8e3216bea4058b3f468636e5605aefeb7a9f589bc55",
	"9b9f132b07cd9fdc206770cb8594caa2334c3d0dfcd66868cdb93c55325b5069",
	"b016848621078c61da6ab36708d5efad04c147753711688157915f9de869fa90",
	"c02ee1d8663522ff935e93cd2d962d44ce250859308250fe88d9a99e1ee3ece6",
	"c26e9fc639b3a7961d078f9b87942e12ea2ccc694cdf0f0005cfbe58db42fa74",
	"c45bb7d34f85c39b9c75559a45f3a9d3fb2ae2c11b1599ced7436e6232338daf",
	"e3add60793d7ef6ac6e98c27d7867962f944d6440d9aeeb1e0343e0e79eaab88",
	"f2aec91e172436755c7372e74ec7556bb9cb3cdbbeeac4707cb2cc62e3b930a3",
	"f780b1b26cfd063a3d541033152ca79d208b55802ad96a38b19916548192f7a5",
	"f88c7055c8d22332f924ebfe738079d75bf34c709ebb14e10d346fdda3f906cb",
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
	for i, t := range targets {
		if err := remove(ctx, kube, t.name, poll); err != nil {
			return i, fmt.Errorf("%.12s: %w", label(t.name), err)
		}
		fmt.Printf("deleted %.12s\n", label(t.name))
	}
	return len(targets), nil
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
