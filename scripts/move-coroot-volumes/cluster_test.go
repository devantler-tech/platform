package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// killed is thrown to stop the program at once, as a lost runner does.
type killed struct{}

// cluster plays the parts of production that this program relies on: the operator and the
// StatefulSets, the binding of claims, and what is in each volume. It fails the test when Coroot
// runs on a volume that does not hold the newest files, or when an old volume is touched.
type cluster struct {
	t    *testing.T
	kube *fake.FakeDynamicClient
	lock sync.Mutex

	made int
	// content is what each volume holds, and newest what the files behind a claim must be.
	content, newest map[string]string
	// changes lists every change this program asked for.
	changes []string
	// before and after are called around the change with that number.
	before func(number int) error
	after  func(number int)
	// broken makes the copy of one claim fail.
	broken string
	// may answers what the identity may do.
	may func(verb, resource string) bool
	// ending counts how often each stopped pod is still seen.
	ending map[string]int
	// loose makes the protection of the claims have no effect.
	loose bool
}

func sets(fields map[string]any, value any, path ...string) {
	if err := unstructured.SetNestedField(fields, value, path...); err != nil {
		panic(err)
	}
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{t: t, content: map[string]string{}, newest: map[string]string{}, ending: map[string]int{}, may: func(string, string) bool { return true }}
	c.kube = fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		claims: "PersistentVolumeClaimList", volumes: "PersistentVolumeList", pods: "PodList", deployments: "DeploymentList",
		statefulSets: "StatefulSetList", coroots: "CorootList", canaries: "CanaryList", backups: "BackupList", restores: "RestoreList",
		fileCopies: "PodVolumeBackupList", storageNodes: "NodeList", blocks: "VolumeList", replicas: "ReplicaList", settings: "SettingList",
		policies: "ValidatingAdmissionPolicyList", bindings: "ValidatingAdmissionPolicyBindingList", reviews: "SelfSubjectAccessReviewList",
	})
	storage := func(class string) map[string]any { return map[string]any{"className": class} }
	c.add(coroots, space, object(coroots, "Coroot", "coroot", nil, map[string]any{"spec": map[string]any{
		"storage": storage(newClass), "prometheus": map[string]any{"storage": storage(newClass)},
		"clickhouse": map[string]any{"storage": storage(newClass), "keeper": map[string]any{"storage": storage(newClass)}},
	}}))
	for name, one := range owners {
		old := "old-" + name
		claim := c.add(claims, space, object(claims, "PersistentVolumeClaim", name, map[string]any{"app.kubernetes.io/component": one.part}, map[string]any{
			"spec": map[string]any{"storageClassName": oldClass, "volumeName": old}, "status": map[string]any{"phase": "Bound"},
		}))
		c.add(volumes, "", object(volumes, "PersistentVolume", old, nil, map[string]any{
			"spec": map[string]any{
				"storageClassName": oldClass, "persistentVolumeReclaimPolicy": "Retain", "capacity": map[string]any{"storage": "10Gi"},
				"csi":      map[string]any{"driver": oldDriver, "volumeHandle": "1"},
				"claimRef": map[string]any{"namespace": space, "name": name, "uid": string(claim.GetUID())},
			}, "status": map[string]any{"phase": "Bound"},
		}))
		c.content[old], c.newest[name] = name, name
	}
	for _, one := range []program{operator, server, clickhouse, prometheus, keeper} {
		class := oldClass
		c.add(one.resource, space, workload(one, class))
	}
	for i := range 3 {
		c.add(storageNodes, longhorn, object(storageNodes, "Node", fmt.Sprintf("prod-worker-%d", i+4), nil, map[string]any{
			"spec": map[string]any{"allowScheduling": true, "disks": map[string]any{"disk": map[string]any{
				"diskType": "block", "allowScheduling": true, "storageReserved": int64(0),
			}}},
			"status": map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", "status": "True"}, map[string]any{"type": "Schedulable", "status": "True"}},
				"diskStatus": map[string]any{"disk": map[string]any{
					"conditions":       []any{map[string]any{"type": "Schedulable", "status": "True"}},
					"storageAvailable": int64(300 << 30), "storageMaximum": int64(400 << 30), "storageScheduled": int64(500 << 30),
				}},
			},
		}))
	}
	c.add(settings, longhorn, object(settings, "Setting", "storage-over-provisioning-percentage", nil, map[string]any{"value": "300"}))
	c.add(backups, veleroSpace, object(backups, "Backup", "done", nil, map[string]any{"status": map[string]any{"phase": "Completed"}}))
	c.add(canaries, "homepage", object(canaries, "Canary", "homepage", nil, map[string]any{"status": map[string]any{"phase": "Succeeded"}}))
	c.settle()
	c.kube.PrependReactor("*", "*", c.react)
	return c
}

func workload(one program, class string) *unstructured.Unstructured {
	kind := "Deployment"
	if one.resource == statefulSets {
		kind = "StatefulSet"
	}
	spec := map[string]any{"replicas": one.copies}
	if one.resource == statefulSets {
		spec["volumeClaimTemplates"] = []any{map[string]any{"spec": map[string]any{"storageClassName": class}}}
	}
	return object(one.resource, kind, one.name, nil, map[string]any{"spec": spec})
}

func (c *cluster) add(resource schema.GroupVersionResource, namespace string, item *unstructured.Unstructured) *unstructured.Unstructured {
	c.t.Helper()
	c.made++
	item.SetNamespace(namespace)
	item.SetUID(types.UID(fmt.Sprintf("uid-%d", c.made)))
	item.SetResourceVersion(fmt.Sprint(c.made))
	if err := c.kube.Tracker().Create(resource, item, namespace); err != nil {
		c.t.Fatal(err)
	}
	return item
}

func (c *cluster) get(resource schema.GroupVersionResource, namespace, name string) *unstructured.Unstructured {
	found, err := c.kube.Tracker().Get(resource, namespace, name)
	if err != nil {
		return nil
	}
	return found.(*unstructured.Unstructured)
}

func (c *cluster) update(resource schema.GroupVersionResource, item *unstructured.Unstructured) {
	c.t.Helper()
	c.made++
	item.SetResourceVersion(fmt.Sprint(c.made))
	if err := c.kube.Tracker().Update(resource, item, item.GetNamespace()); err != nil {
		c.t.Fatal(err)
	}
}

// edit changes one object before a test.
func (c *cluster) edit(resource schema.GroupVersionResource, namespace, name string, value any, path ...string) {
	c.t.Helper()
	item := c.get(resource, namespace, name)
	sets(item.Object, value, path...)
	c.update(resource, item)
}

func (c *cluster) guarded() bool {
	return !c.loose && c.get(policies, "", guard) != nil && c.get(bindings, "", guard) != nil
}

// settle does what the controllers of the cluster do after a change.
func (c *cluster) settle() {
	if item := c.get(deployments, space, operator.name); count(*item, "spec", "replicas") > 0 {
		for name, one := range owners {
			if c.get(claims, space, name) == nil && !c.guarded() {
				made := c.add(volumes, "", object(volumes, "PersistentVolume", fmt.Sprintf("empty-%d", c.made), nil, map[string]any{"spec": map[string]any{"storageClassName": newClass}}))
				c.add(claims, space, object(claims, "PersistentVolumeClaim", name, map[string]any{"app.kubernetes.io/component": one.part}, map[string]any{
					"spec": map[string]any{"storageClassName": newClass, "volumeName": made.GetName()}, "status": map[string]any{"phase": "Bound"},
				}))
			}
		}
		for _, one := range []program{server, clickhouse} {
			if set := c.get(statefulSets, space, one.name); set == nil {
				c.add(statefulSets, space, workload(one, newClass))
			} else if count(*set, "spec", "replicas") != one.copies {
				c.edit(statefulSets, space, one.name, one.copies, "spec", "replicas")
			}
		}
	}
	for _, one := range []program{operator, server, clickhouse, prometheus, keeper} {
		item := c.get(one.resource, space, one.name)
		want := int64(0)
		if item != nil {
			want = count(*item, "spec", "replicas")
		}
		labels := map[string]any{"app.kubernetes.io/managed-by": "coroot-operator", "app.kubernetes.io/part-of": "coroot", "app.kubernetes.io/component": one.part}
		if one == operator {
			labels = map[string]any{"app.kubernetes.io/name": operator.name}
		}
		running := int64(0)
		for i := range one.copies {
			name := fmt.Sprintf("%s-%d", one.name, i)
			exists := c.get(pods, space, name) != nil
			if i >= want {
				if _, ends := c.ending[name]; exists && !ends {
					c.ending[name] = 3
				}
				continue
			}
			if _, ends := c.ending[name]; ends {
				c.stopped(name)
				exists = false
			}
			if !exists && !c.launch(one, i) {
				continue
			}
			running++
			if !exists {
				c.add(pods, space, object(pods, "Pod", name, labels, map[string]any{"status": map[string]any{"phase": "Running"}}))
			}
		}
		if item != nil && (count(*item, "status", "readyReplicas") != running || count(*item, "status", "replicas") != want) {
			for _, field := range []string{"readyReplicas", "updatedReplicas"} {
				sets(item.Object, running, "status", field)
			}
			sets(item.Object, want, "status", "replicas")
			c.update(one.resource, item)
		}
	}
}

// stopped removes a pod that has ended.
func (c *cluster) stopped(name string) {
	delete(c.ending, name)
	if err := c.kube.Tracker().Delete(pods, space, name); err != nil {
		c.t.Fatal(err)
	}
}

// launch starts one pod of Coroot if its claim is there, and looks at what it finds.
func (c *cluster) launch(one program, number int64) bool {
	name := "data-" + one.name
	if one.resource == statefulSets {
		name = fmt.Sprintf("%s-%d", name, number)
	}
	if owners[name] != one {
		return true
	}
	claim := c.get(claims, space, name)
	if claim == nil || text(*claim, "status", "phase") != "Bound" {
		return false
	}
	volume := text(*claim, "spec", "volumeName")
	if c.content[volume] != c.newest[name] {
		c.t.Errorf("%s runs on %s, which holds %q instead of %q", name, volume, c.content[volume], c.newest[name])
	}
	c.newest[name] += "+"
	c.content[volume] = c.newest[name]
	return true
}

func conflict(resource schema.GroupVersionResource, name string) error {
	return apierrors.NewConflict(resource.GroupResource(), name, errors.New("changed meanwhile"))
}

func (c *cluster) react(action clienttesting.Action) (bool, runtime.Object, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	resource := action.GetResource()
	pass := func() (bool, runtime.Object, error) { return clienttesting.ObjectReaction(c.kube.Tracker())(action) }
	if action.GetVerb() == "list" && resource == pods {
		for _, name := range slices.Sorted(maps.Keys(c.ending)) {
			if c.ending[name]--; c.ending[name] == 0 {
				c.stopped(name)
			}
		}
	}
	switch action := action.(type) {
	case clienttesting.CreateActionImpl:
		item := action.GetObject().(*unstructured.Unstructured)
		if resource == reviews {
			answer := item.DeepCopy()
			verb, asked := text(*item, "spec", "resourceAttributes", "verb"), text(*item, "spec", "resourceAttributes", "resource")
			sets(answer.Object, c.may(verb, asked), "status", "allowed")
			return true, answer, nil
		}
		refused := resource == claims && c.guarded() && strings.HasPrefix(item.GetName(), "data-coroot-") && text(*item, "spec", "volumeName") == ""
		if refused {
			return true, nil, errors.New(guardMessage)
		}
		if len(action.GetCreateOptions().DryRun) > 0 {
			return true, item, nil
		}
		return c.change("create "+resource.Resource+" "+item.GetName(), func() (runtime.Object, error) {
			if c.get(resource, action.GetNamespace(), item.GetName()) != nil {
				return nil, apierrors.NewAlreadyExists(resource.GroupResource(), item.GetName())
			}
			made := c.add(resource, action.GetNamespace(), item.DeepCopy())
			switch resource {
			case pods:
				c.help(made)
			case claims:
				c.bind(made)
			}
			return made, nil
		})
	case clienttesting.DeleteActionImpl:
		name := action.GetName()
		return c.change("delete "+resource.Resource+" "+name, func() (runtime.Object, error) {
			item := c.get(resource, action.GetNamespace(), name)
			if item == nil {
				return nil, apierrors.NewNotFound(resource.GroupResource(), name)
			}
			if resource != policies && resource != bindings {
				expected := action.DeleteOptions.Preconditions
				if expected == nil || expected.UID == nil || expected.ResourceVersion == nil {
					c.t.Errorf("%s was deleted without saying which one", name)
				} else if *expected.UID != item.GetUID() || *expected.ResourceVersion != item.GetResourceVersion() {
					return nil, conflict(resource, name)
				}
			}
			if resource == volumes {
				c.t.Errorf("volume %s was deleted", name)
			}
			if resource == claims {
				c.edit(volumes, "", text(*item, "spec", "volumeName"), "Released", "status", "phase")
			}
			_, _, err := pass()
			return nil, err
		})
	case clienttesting.PatchActionImpl:
		name := action.GetName()
		return c.change("patch "+resource.Resource+" "+name, func() (runtime.Object, error) {
			item := c.get(resource, action.GetNamespace(), name)
			if item == nil {
				return nil, apierrors.NewNotFound(resource.GroupResource(), name)
			}
			if resource == volumes && text(*item, "spec", "storageClassName") == oldClass {
				c.t.Errorf("the old volume %s was changed", name)
			}
			patch := &unstructured.Unstructured{}
			if err := patch.UnmarshalJSON(append([]byte(`{"kind":"Patch","apiVersion":"v1",`), action.GetPatch()[1:]...)); err != nil {
				return nil, err
			}
			if patch.GetUID() != item.GetUID() {
				c.t.Errorf("%s was changed without saying which one", name)
			}
			if version := patch.GetResourceVersion(); version != "" && version != item.GetResourceVersion() {
				return nil, conflict(resource, name)
			}
			_, after, err := pass()
			if err != nil {
				return nil, err
			}
			changed := after.(*unstructured.Unstructured)
			c.update(resource, changed)
			return changed, nil
		})
	}
	return false, nil, nil
}

// change counts a change, lets a test disturb it, and lets the controllers react to it.
func (c *cluster) change(what string, do func() (runtime.Object, error)) (bool, runtime.Object, error) {
	number := len(c.changes)
	c.changes = append(c.changes, what)
	if c.before != nil {
		if err := c.before(number); err != nil {
			return true, nil, err
		}
	}
	result, err := do()
	c.settle()
	if c.after != nil {
		c.after(number)
	}
	return true, result, err
}

// bind gives a claim the volume that it names, if that volume waits for it.
func (c *cluster) bind(claim *unstructured.Unstructured) {
	name := text(*claim, "spec", "volumeName")
	if name == "" {
		return
	}
	volume := c.get(volumes, "", name)
	if text(*volume, "spec", "claimRef", "name") != claim.GetName() || text(*volume, "spec", "claimRef", "uid") != "" {
		return
	}
	sets(volume.Object, string(claim.GetUID()), "spec", "claimRef", "uid")
	c.update(volumes, volume)
	sets(claim.Object, "Bound", "status", "phase")
	c.update(claims, claim)
}

// help plays a helper: the first use of a claim makes its volume, and a copy fills it.
func (c *cluster) help(pod *unstructured.Unstructured) {
	mounts, _, _ := unstructured.NestedSlice(pod.Object, "spec", "volumes")
	from, to := "", ""
	for _, raw := range mounts {
		mount := raw.(map[string]any)
		wanted := mount["persistentVolumeClaim"].(map[string]any)
		claim := c.get(claims, space, wanted["claimName"].(string))
		if claim == nil {
			c.t.Errorf("%s uses a claim that is not there", pod.GetName())
			return
		}
		if text(*claim, "spec", "volumeName") == "" {
			name := fmt.Sprintf("new-%d", c.made)
			size, _, _ := unstructured.NestedString(claim.Object, "spec", "resources", "requests", "storage")
			c.add(volumes, "", object(volumes, "PersistentVolume", name, nil, map[string]any{"spec": map[string]any{
				"storageClassName": newClass, "persistentVolumeReclaimPolicy": "Retain", "capacity": map[string]any{"storage": size},
				"csi":      map[string]any{"driver": newDriver, "volumeHandle": name},
				"claimRef": map[string]any{"namespace": space, "name": claim.GetName(), "uid": string(claim.GetUID())},
			}}))
			c.add(blocks, longhorn, object(blocks, "Volume", name, nil, map[string]any{"status": map[string]any{"actualSize": int64(8 << 30)}}))
			for i := range 3 {
				c.add(replicas, longhorn, object(replicas, "Replica", fmt.Sprintf("%s-%d", name, i), nil, map[string]any{"spec": map[string]any{
					"volumeName": name, "nodeID": fmt.Sprintf("prod-worker-%d", i+4), "healthyAt": "now",
				}}))
			}
			sets(claim.Object, name, "spec", "volumeName")
			sets(claim.Object, "Bound", "status", "phase")
			c.update(claims, claim)
		}
		volume := text(*claim, "spec", "volumeName")
		if wanted["readOnly"] == true {
			from = volume
		} else {
			to = volume
			if strings.HasPrefix(volume, "old-") {
				c.t.Errorf("%s may write to %s", pod.GetName(), volume)
			}
		}
	}
	inside, _, _ := unstructured.NestedSlice(pod.Object, "spec", "containers")
	for _, raw := range inside[0].(map[string]any)["volumeMounts"].([]any) {
		if mount := raw.(map[string]any); mount["name"] == "source" && mount["readOnly"] != true {
			c.t.Errorf("%s may write to its source", pod.GetName())
		}
	}
	if selected, _, _ := unstructured.NestedStringMap(pod.Object, "spec", "nodeSelector"); selected["platform.devantler.tech/baseline-worker"] != "true" {
		c.t.Errorf("%s would be refused, because it may run on any server", pod.GetName())
	}
	phase := "Succeeded"
	if pod.GetName() != "coroot-move-prepare" && (from == "" || !strings.HasPrefix(to, "new-")) {
		c.t.Errorf("%s copies %q to %q", pod.GetName(), from, to)
	}
	if from != "" {
		for _, one := range moving {
			for i := range one.copies {
				if c.get(pods, space, fmt.Sprintf("%s-%d", one.name, i)) != nil {
					c.t.Errorf("%s copies while %s runs", pod.GetName(), one.name)
				}
			}
		}
		c.content[to] = c.content[from]
		if from == "old-"+c.broken {
			c.content[to], phase = "half", "Failed"
		}
	}
	sets(pod.Object, phase, "status", "phase")
	c.update(pods, pod)
}

func (c *cluster) operation() operation {
	return operation{kube: client{c.kube}, pause: 100 * time.Microsecond}
}

// client refuses calls after a cancellation, which the fake one does not.
type client struct{ dynamic.Interface }

func (c client) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	all := c.Interface.Resource(resource)
	return everywhere{within{all}, all}
}

type everywhere struct {
	within
	all dynamic.NamespaceableResourceInterface
}

func (e everywhere) Namespace(name string) dynamic.ResourceInterface {
	return within{e.all.Namespace(name)}
}

type within struct{ dynamic.ResourceInterface }

func (w within) Get(ctx context.Context, name string, options metav1.GetOptions, sub ...string) (*unstructured.Unstructured, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return w.ResourceInterface.Get(ctx, name, options, sub...)
}

func (w within) List(ctx context.Context, options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return w.ResourceInterface.List(ctx, options)
}

func (w within) Create(ctx context.Context, item *unstructured.Unstructured, options metav1.CreateOptions, sub ...string) (*unstructured.Unstructured, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return w.ResourceInterface.Create(ctx, item, options, sub...)
}

func (w within) Delete(ctx context.Context, name string, options metav1.DeleteOptions, sub ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.ResourceInterface.Delete(ctx, name, options, sub...)
}

func (w within) Patch(ctx context.Context, name string, kind types.PatchType, data []byte, options metav1.PatchOptions, sub ...string) (*unstructured.Unstructured, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return w.ResourceInterface.Patch(ctx, name, kind, data, options, sub...)
}

// wants requires that Coroot runs completely, and on which storage.
func (c *cluster) wants(class string) {
	c.t.Helper()
	for _, one := range []program{operator, server, clickhouse, prometheus, keeper} {
		if err := c.operation().complete(c.t.Context(), one); err != nil {
			c.t.Error(err)
		}
	}
	for name := range owners {
		claim := c.get(claims, space, name)
		if claim == nil || text(*claim, "spec", "storageClassName") != class {
			c.t.Errorf("claim %s is not on %s", name, class)
			continue
		}
		if class == newClass && (claim.GetAnnotations()[previous] != "old-"+name || len(claim.GetOwnerReferences()) != 1 ||
			claim.GetLabels()["app.kubernetes.io/component"] != owners[name].part) {
			c.t.Errorf("claim %s does not name its old volume, its owner and its part", name)
		}
	}
	for name := range maps.Keys(owners) {
		if c.get(volumes, "", "old-"+name) == nil {
			c.t.Errorf("the old volume of %s is gone", name)
		}
	}
	list, err := c.kube.Tracker().List(pods, pods.GroupVersion().WithKind("Pod"), space)
	if err != nil {
		c.t.Fatal(err)
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, item := range items {
		if name := item.(metav1.Object).GetName(); strings.HasPrefix(name, "coroot-move-") {
			c.t.Errorf("helper %s is left", name)
		}
	}
	if c.get(policies, "", guard) != nil || c.get(bindings, "", guard) != nil {
		c.t.Error("the protection of the claims is left")
	}
}
