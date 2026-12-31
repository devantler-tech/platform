package main

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	bound    = "11111111-1111-4111-8111-111111111111"
	released = "22222222-2222-4222-8222-222222222222"
	live     = "33333333-3333-4333-8333-333333333333"
)

var approvedInTest = []string{label("pvc-" + bound), label("pvc-" + released)}

func object(apiVersion, kind, namespace, name, uid string, fields map[string]any) *unstructured.Unstructured {
	content := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "uid": uid}}
	if namespace != "" {
		content["metadata"].(map[string]any)["namespace"] = namespace
	}
	for key, value := range fields {
		content[key] = value
	}
	return &unstructured.Unstructured{Object: content}
}

func volume(uid, claim, phase, state string) []runtime.Object {
	name := "pvc-" + uid
	return []runtime.Object{
		object("v1", "PersistentVolume", "", name, "pv-"+uid, map[string]any{
			"spec": map[string]any{
				reclaimPolicy: "Retain",
				"csi":         map[string]any{"driver": "driver.longhorn.io", "volumeHandle": name},
				"claimRef":    map[string]any{"namespace": "shop", "name": claim, "uid": uid},
			},
			"status": map[string]any{"phase": phase},
		}),
		object("longhorn.io/v1beta2", "Volume", longhornSystem, name, "lh-"+uid, map[string]any{"status": map[string]any{"state": state}}),
	}
}

// fixture has a volume whose claim remains, a released one whose name a live claim has
// taken over, and that live claim's own volume.
func fixture() []runtime.Object {
	out := append(volume(bound, "old-data", "Bound", "detached"), volume(released, "data", "Released", "detached")...)
	out = append(out, volume(live, "data", "Bound", "attached")...)
	return append(out,
		object("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding", "", guardName, string(guard[0].uid), nil),
		object("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy", "", guardName, string(guard[1].uid), nil),
		object("v1", "PersistentVolumeClaim", "shop", "old-data", bound, map[string]any{"spec": map[string]any{"volumeName": "pvc-" + bound}}),
		object("v1", "PersistentVolumeClaim", "shop", "data", live, map[string]any{"spec": map[string]any{"volumeName": "pvc-" + live}}),
		object("apps/v1", "Deployment", "shop", "shop", "d", mounts("data")))
}

func mounts(claim string) map[string]any {
	return map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"volumes": []any{map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": claim}}},
	}}}}
}

// cluster acts like Kubernetes: deleting a claim releases its volume, and a released
// volume with the policy Delete goes away with its storage.
func cluster(objects ...runtime.Object) *fake.FakeDynamicClient {
	kinds := map[schema.GroupVersionResource]string{
		policies: "ValidatingAdmissionPolicyList", bindings: "ValidatingAdmissionPolicyBindingList",
		claims: "PersistentVolumeClaimList", volumes: "PersistentVolumeList", attachments: "VolumeAttachmentList", longhorn: "VolumeList",
		databases: "ClusterList", layers: "KustomizationList",
	}
	for i, kind := range []string{"PodList", "DeploymentList", "StatefulSetList", "DaemonSetList", "JobList", "CronJobList"} {
		kinds[workloads[i]] = kind
	}
	kube := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, objects...)
	kube.PrependReactor("delete", "persistentvolumeclaims", func(action clienttesting.Action) (bool, runtime.Object, error) {
		request := action.(clienttesting.DeleteActionImpl)
		claim, err := kube.Tracker().Get(claims, request.Namespace, request.Name)
		if err != nil {
			return true, nil, err
		}
		uid := string(claim.(*unstructured.Unstructured).GetUID())
		if want := request.DeleteOptions.Preconditions; want == nil || want.UID == nil || string(*want.UID) != uid {
			panic("the claim was deleted without its UID")
		}
		pv, err := kube.Tracker().Get(volumes, "", "pvc-"+uid)
		if err != nil {
			return true, nil, err
		}
		_ = unstructured.SetNestedField(pv.(*unstructured.Unstructured).Object, "Released", "status", "phase")
		return false, nil, kube.Tracker().Update(volumes, pv, "")
	})
	kube.PrependReactor("get", "persistentvolumes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.GetAction).GetName()
		pv, err := kube.Tracker().Get(volumes, "", name)
		if err == nil && text(pv.(*unstructured.Unstructured), "spec", reclaimPolicy) == "Delete" &&
			text(pv.(*unstructured.Unstructured), "status", "phase") == "Released" {
			_ = kube.Tracker().Delete(volumes, "", name)
			_ = kube.Tracker().Delete(longhorn, longhornSystem, name)
		}
		return false, nil, nil
	})
	return kube
}

// guarded refuses the reclaim policy Delete while the leftover rule exists, and once more
// after its removal, as an API server does that has not noticed it yet.
func guarded(kube *fake.FakeDynamicClient) (refusals *int) {
	refusals = new(int)
	kube.PrependReactor("patch", "persistentvolumes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		_, err := kube.Tracker().Get(bindings, "", guardName)
		if err == nil || *refusals == 0 {
			*refusals++
			return true, nil, apierrors.NewForbidden(volumes.GroupResource(), action.(clienttesting.PatchAction).GetName(), nil)
		}
		return false, nil, nil
	})
	return refusals
}

func TestRemovesTheLeftoverRuleBeforeTheVolumes(t *testing.T) {
	kube := cluster(fixture()...)
	refusals := guarded(kube)
	if deleted, err := try(kube); err != nil || deleted != 2 || *refusals != 1 {
		t.Fatalf("deleted %d after %d refusals: %v", deleted, *refusals, err)
	}
	for _, g := range guard {
		if _, err := kube.Tracker().Get(g.resource, "", guardName); !apierrors.IsNotFound(err) {
			t.Fatalf("the leftover %s is still there", g.resource.Resource)
		}
	}
}

func try(kube *fake.FakeDynamicClient) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return discard(ctx, kube, approvedInTest, time.Millisecond)
}

func changes(kube *fake.FakeDynamicClient) (count int) {
	for _, action := range kube.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" {
			count++
		}
	}
	return count
}

func TestDeletesOnlyTheApprovedVolumes(t *testing.T) {
	kube := cluster(fixture()...)
	if deleted, err := try(kube); err != nil || deleted != 2 {
		t.Fatalf("deleted %d: %v", deleted, err)
	}
	for _, uid := range []string{bound, released} {
		if _, err := kube.Tracker().Get(longhorn, longhornSystem, "pvc-"+uid); err == nil {
			t.Fatalf("the storage of %s is still there", uid)
		}
	}
	pv, err := kube.Tracker().Get(volumes, "", "pvc-"+live)
	if err != nil || text(pv.(*unstructured.Unstructured), "spec", reclaimPolicy) != "Retain" {
		t.Fatalf("the live volume was touched: %v", err)
	}
	if _, err := kube.Tracker().Get(claims, "shop", "data"); err != nil {
		t.Fatalf("the live claim with the old name was touched: %v", err)
	}
	before := changes(kube)
	if deleted, err := try(kube); err != nil || deleted != 0 || changes(kube) != before {
		t.Fatalf("a repeated run must change nothing: %v", err)
	}
}

func TestRefusesBeforeAnyChange(t *testing.T) {
	edit := func(kind, name string, change func(*unstructured.Unstructured)) []runtime.Object {
		objects := fixture()
		for _, o := range objects {
			if u := o.(*unstructured.Unstructured); u.GetKind() == kind && u.GetName() == name {
				change(u)
			}
		}
		return objects
	}
	set := func(value string, path ...string) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, value, path...) }
	}
	pod := object("v1", "Pod", "shop", "done", "p", map[string]any{
		"spec":   mounts("old-data")["spec"].(map[string]any)["template"].(map[string]any)["spec"],
		"status": map[string]any{"phase": "Succeeded"},
	})
	job := map[string]any{"spec": map[string]any{"jobTemplate": mounts("old-data")}}
	for name, test := range map[string]struct {
		objects []runtime.Object
		reason  string
	}{
		"attached storage":   {edit("Volume", "pvc-"+released, set("attached", "status", "state")), "not detached"},
		"another driver":     {edit("PersistentVolume", "pvc-"+released, set("csi.hetzner.cloud", "spec", "csi", "driver")), "not the Longhorn volume"},
		"another claim":      {edit("PersistentVolume", "pvc-"+released, set(live, "spec", "claimRef", "uid")), "claim it was made for"},
		"reused by a claim":  {edit("PersistentVolumeClaim", "data", set("pvc-"+released, "spec", "volumeName")), "a newer claim"},
		"finished pod":       {append(fixture(), pod), "pods names the claim"},
		"idle deployment":    {append(fixture(), object("apps/v1", "Deployment", "shop", "idle", "i", mounts("old-data"))), "deployments names the claim"},
		"scheduled job":      {append(fixture(), object("batch/v1", "CronJob", "shop", "nightly", "c", job)), "cronjobs names the claim"},
		"volume attachment":  {append(fixture(), object("storage.k8s.io/v1", "VolumeAttachment", "", "a", "a", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeName": "pvc-" + released}}})), "is attached"},
		"storage without PV": {append(fixture()[1:2], fixture()[2:]...), "outlived"},
		"another rule":       {edit("ValidatingAdmissionPolicy", guardName, func(u *unstructured.Unstructured) { u.SetUID("other") }), "not the reviewed one"},
		"owned claim": {edit("PersistentVolumeClaim", "old-data", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"apiVersion": "v1", "kind": "Cluster", "name": "db", "uid": "o"}}, "metadata", "ownerReferences")
		}), "an operator owns"},
	} {
		t.Run(name, func(t *testing.T) {
			kube := cluster(test.objects...)
			if deleted, err := try(kube); deleted != 0 || err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("deleted %d, want a refusal for %q: %v", deleted, test.reason, err)
			}
			if changes(kube) != 0 {
				t.Fatal("something was changed before the refusal")
			}
		})
	}
}

// declared is a Flux layer that has applied these inventory entries.
func declared(ids ...string) runtime.Object {
	entries := []any{}
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	return object("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "apps", "k", map[string]any{
		"status": map[string]any{"inventory": map[string]any{"entries": entries}},
	})
}

// withDatabase adds a database that owns the claim "old-data", and lets its deletion take
// the claim along, as the garbage collector does.
func withDatabase(uid string, layer runtime.Object) *fake.FakeDynamicClient {
	objects := append(fixture(), layer, object("postgresql.cnpg.io/v1", "Cluster", databaseNamespace, databaseName, uid, nil))
	for _, o := range objects {
		if u := o.(*unstructured.Unstructured); u.GetKind() == "PersistentVolumeClaim" && u.GetName() == "old-data" {
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{
				"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": databaseName, "uid": uid,
			}}, "metadata", "ownerReferences")
		}
	}
	kube := cluster(objects...)
	kube.PrependReactor("delete", "clusters", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if want := action.(clienttesting.DeleteActionImpl).DeleteOptions.Preconditions; want == nil || want.UID == nil || *want.UID != databaseUID {
			panic("the database was deleted without its UID")
		}
		pv, err := kube.Tracker().Get(volumes, "", "pvc-"+bound)
		if err != nil {
			return true, nil, err
		}
		_ = unstructured.SetNestedField(pv.(*unstructured.Unstructured).Object, "Released", "status", "phase")
		if err := kube.Tracker().Update(volumes, pv, ""); err != nil {
			return true, nil, err
		}
		return false, nil, kube.Tracker().Delete(claims, "shop", "old-data")
	})
	return kube
}

func retire(kube *fake.FakeDynamicClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return removeDatabase(ctx, kube, approvedInTest, time.Millisecond)
}

func TestDeletesTheRetiredDatabaseBeforeItsVolume(t *testing.T) {
	kube := withDatabase(string(databaseUID), declared("shop_shop_apps_Deployment"))
	if deleted, err := try(kube); err == nil || deleted != 0 || changes(kube) != 0 {
		t.Fatalf("the volume of a running database must be refused: deleted %d: %v", deleted, err)
	}
	if err := retire(kube); err != nil {
		t.Fatal(err)
	}
	if deleted, err := try(kube); err != nil || deleted != 2 {
		t.Fatalf("deleted %d: %v", deleted, err)
	}
	before := changes(kube)
	if err := retire(kube); err != nil || changes(kube) != before {
		t.Fatalf("a repeated run must change nothing: %v", err)
	}
}

func TestKeepsADatabaseThatIsNotRetired(t *testing.T) {
	for name, test := range map[string]struct {
		kube   *fake.FakeDynamicClient
		reason string
	}{
		"still declared":   {withDatabase(string(databaseUID), declared("shop_shop_apps_Deployment", databaseEntry)), "still declared"},
		"another database": {withDatabase("other", declared("shop_shop_apps_Deployment")), "not the reviewed one"},
		"empty inventory":  {withDatabase(string(databaseUID), declared()), "is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := retire(test.kube); err == nil || !strings.Contains(err.Error(), test.reason) || changes(test.kube) != 0 {
				t.Fatalf("want a refusal for %q before any change: %v", test.reason, err)
			}
		})
	}
}

func TestTheApprovedListHoldsOneVolume(t *testing.T) {
	seen := map[string]bool{}
	for _, hash := range approved {
		if raw, err := hex.DecodeString(hash); err != nil || len(raw) != 32 || seen[hash] {
			t.Fatalf("invalid or repeated entry %.12s", hash)
		}
		seen[hash] = true
	}
	if len(seen) != 1 {
		t.Fatalf("this run has 1 approved volume, the list has %d", len(seen))
	}
}
