// Command delete-replaced-volumes deletes volumes that nothing uses any more, from an exact
// list that the maintainer approved. Deleting them cannot be undone.
//
// It follows "To discard the data" in docs/adr/storage-retention.md. Every volume is
// checked before the first one is changed: a volume that anything mounts or names, or
// that an operator owns, stops the whole run.
//
// The volumes of earlier lists are gone (#5582, #9174). This list holds the 22 Hetzner disks
// from before the move to Longhorn (#9274), approved on 31 December 2026.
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
	"regexp"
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
	longhornDriver  = "driver.longhorn.io"
	hetznerDriver   = "csi.hetzner.cloud"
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

// hetznerID is how Hetzner names a disk: a number.
var hetznerID = regexp.MustCompile(`^[1-9][0-9]*$`)

// approved holds the SHA-256 of each volume's name. A name is "pvc-" and the UID of the
// claim it was made for, so it is never used again. The hash keeps the names out of
// this public repository.
var approved = []string{
	"0236d313e0e1ed10e716b9e2f65b1230e5ef6790dd6d41759e8ec0eb7cb23c7d",
	"147dfcec36d5491c4de30e7a81666e1c572cb8e71751990e415e6da448b02cc4",
	"2f966ea4e5f70e02999df2acbe0d9538c5d0b6213013dd35e9cf047b9752bd90",
	"30ba6ad6c9ce340b83e8a9b9ce20a82bf6b9a60f7e4fec0191e5210cd33675f9",
	"32465d9099595c66674d8087f7e6a1e25bf7ec7cee9b31dbb87bc82bd6a49e71",
	"3a45e84287d30a0fbdce55bc67dfebef5ea4e85f2fdf619520576c794c1d8145",
	"3cd7f02b8c13b9ff9cba18baebb666e688badbc6d28086cdebc241eb4eaa8b48",
	"543f6e116166e1498f7db8a1df83f7ab612ef313464bb6d22e8ba1103ce15da1",
	"56eb2e156decf0f1c1fc6fd0264fd4a4feb1c41324254d522da7f40fe7a8f828",
	"689a474b27942c257c2d3b118db5125324a0af56ba084252aff31dac470f22ce",
	"83ab9a17421a7a04d2e63a8b9e972e7b9a98e6a4d5f03a085f69ff1a7dba6d21",
	"85c38cbc6d260b78d6bf0351d180d4fcf935d981c7881427efff922ec8305c39",
	"86955f2b1c4d136631533e2e16c945f578fbb7809fdfd43312f4334961500d37",
	"a7546b1bf38b0a6c3f73eec9853b5272932436e3e488c4b7e86db936d74cff7d",
	"b78f105970494b59a26489f4dbaad72f78f0c5dd22b8dd9038b0a8f506bf01b7",
	"bbe28405aea240bbe43817c0997c13420eed34ff4af26a530743512ec39e609f",
	"bca25b7bcc2106b11e10f96552497ec51e5a5c8229d8f84dd13964f3d2fd540d",
	"bf70cfbae7ac4f3e64130639d18c391890db364f836b9e996e03c6e12105e002",
	"c05c93b7240c92dee6bb3d65b12e97837b73671e4c4a0d1b247d0eb741609bbc",
	"cdc9939d052e4c4e7e00752798e24ff798ffdaa25916509004f53403bda5a426",
	"cf7c6b54fee1fed8e2d92e3555a2b74503e4412d93f5d1ae432ea6d9a28bb3cc",
	"fc3acbf45d362e6615cbd84ef9638c18433f6ef67eb87647ec0a6f3eb32d3f0c",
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
	driver, handle := text(pv, "spec", "csi", "driver"), text(pv, "spec", "csi", "volumeHandle")
	policy, phase := text(pv, "spec", reclaimPolicy), text(pv, "status", "phase")
	switch {
	case driver == longhornDriver && handle != name:
		return t, errors.New("not the Longhorn volume of that name")
	case driver == hetznerDriver && !hetznerID.MatchString(handle):
		return t, errors.New("not a Hetzner disk")
	case driver != longhornDriver && driver != hetznerDriver:
		return t, errors.New("unknown storage driver")
	case t.namespace == "" || t.claim == "" || "pvc-"+text(pv, "spec", "claimRef", "uid") != name:
		return t, errors.New("the claim it was made for is unknown")
	case policy != "Retain" && policy != "Delete", phase != "Bound" && phase != "Released":
		return t, errors.New("unexpected reclaim policy or phase")
	}
	if driver == longhornDriver {
		storage, err := kube.Resource(longhorn).Namespace(longhornSystem).Get(ctx, name, metav1.GetOptions{})
		if err != nil || text(storage, "status", "state") != "detached" {
			return t, errors.New("the Longhorn volume is not detached")
		}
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
			if names(users.Items[i].Object, t.claim) && !finishedJob(&users.Items[i]) {
				return t, fmt.Errorf("one of the %s names the claim", resource.Resource)
			}
		}
	}
	return t, nil
}

// finishedJob reports whether the object is a Job that has ended. It never starts a pod
// again, and a pod it left behind is checked by itself.
func finishedJob(object *unstructured.Unstructured) bool {
	if object.GetKind() != "Job" {
		return false
	}
	conditions, _, err := unstructured.NestedSlice(object.Object, "status", "conditions")
	return err == nil && slices.ContainsFunc(conditions, func(value any) bool {
		condition, ok := value.(map[string]any)
		return ok && condition["status"] == "True" && (condition["type"] == "Complete" || condition["type"] == "Failed")
	})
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
