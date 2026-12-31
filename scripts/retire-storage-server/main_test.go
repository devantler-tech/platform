package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	target = "autoscale-longhorn-v2-fedcba9876543210"
	other  = "autoscale-longhorn-v1-0123456789abcdef"
)

type object = map[string]any

func item(api, kind, namespace, name string, fields object) *unstructured.Unstructured {
	meta := object{"name": name, "uid": "uid-" + name}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	for key, value := range fields {
		if key == "metadata" {
			for name, value := range value.(object) {
				meta[name] = value
			}
		}
	}
	result := object{"apiVersion": api, "kind": kind, "metadata": meta}
	for key, value := range fields {
		if key != "metadata" {
			result[key] = value
		}
	}
	return &unstructured.Unstructured{Object: result}
}

func longhorn(kind, name string, fields object) *unstructured.Unstructured {
	return item("longhorn.io/v1beta2", kind, longhornNamespace, name, fields)
}

func isTrue(kind string) []any { return []any{object{"type": kind, "status": "True"}} }

func storageNode(name string, use bool) *unstructured.Unstructured {
	return longhorn("Node", name, object{
		"spec": object{"allowScheduling": use, "evictionRequested": !use, "disks": object{
			"v2": object{"diskType": "block", "allowScheduling": true, "storageReserved": int64(100)},
		}},
		"status": object{"conditions": isTrue("Ready"), "diskStatus": object{"v2": object{
			"storageAvailable": int64(900), "storageMaximum": int64(1000), "storageScheduled": int64(500), "conditions": isTrue("Schedulable"),
		}}},
	})
}

func replica(volume, node string) *unstructured.Unstructured {
	return longhorn("Replica", volume+"-"+node, object{"spec": object{
		"volumeName": volume, "nodeID": node, "healthyAt": "2026-12-01T00:00:00Z", "failedAt": "",
	}})
}

func pod(name, owner string) *unstructured.Unstructured {
	return item("v1", "Pod", "apps", name, object{
		"metadata": object{"ownerReferences": []any{object{"apiVersion": "v1", "kind": owner, "name": "owner", "uid": "u"}}},
		"spec":     object{"nodeName": target}, "status": object{"phase": "Running"},
	})
}

func autoscaler(pools ...string) *unstructured.Unstructured {
	command := []any{"./cluster-autoscaler"}
	for _, pool := range pools {
		command = append(command, "--nodes=0:4:cx43:fsn1:"+pool)
	}
	return item("apps/v1", "Deployment", "kube-system", "autoscaler", object{
		"metadata": object{"generation": int64(7)},
		"spec": object{"replicas": int64(1), "template": object{
			"spec": object{"containers": []any{object{"name": "autoscaler", "command": command}}},
		}},
		"status": object{"observedGeneration": int64(7), "replicas": int64(1), "updatedReplicas": int64(1)},
	})
}

// cluster has one attached and one detached volume. At the start both have a copy on the
// target; emptied, both have three elsewhere.
func cluster(emptied bool) map[string]*unstructured.Unstructured {
	home := "prod-worker-1"
	if emptied {
		home = "prod-worker-3"
	}
	objects := []*unstructured.Unstructured{
		storageNode(target, !emptied), storageNode(other, true),
		storageNode("prod-worker-1", true), storageNode("prod-worker-2", true), storageNode("prod-worker-3", true),
		longhorn("Volume", "used", object{
			"spec":   object{"dataEngine": "v2", "size": "400"},
			"status": object{"state": "attached", "robustness": "healthy", "actualSize": int64(100)},
		}),
		longhorn("Volume", "idle", object{
			"spec":   object{"dataEngine": "v2", "size": "400"},
			"status": object{"state": "detached", "robustness": "unknown", "actualSize": "100"},
		}),
		longhorn("Engine", "used-e", object{"spec": object{"nodeID": home}}),
		longhorn("Setting", "storage-over-provisioning-percentage", object{"value": "200"}),
		item("velero.io/v1", "Backup", "velero", "nightly", object{"status": object{"phase": "Completed"}}),
		item("v1", "Node", "", target, object{"spec": object{"providerID": "hcloud://42", "unschedulable": emptied}}),
	}
	places := []string{target, other, "prod-worker-1"}
	if emptied {
		places = []string{other, "prod-worker-1", "prod-worker-2"}
	}
	for _, volume := range []string{"used", "idle"} {
		for _, place := range places {
			objects = append(objects, replica(volume, place))
		}
	}
	if emptied {
		objects = append(objects, autoscaler("autoscale-cx43", "autoscale-longhorn-v1"))
	} else {
		objects = append(objects, autoscaler("autoscale-cx43", "autoscale-longhorn-v1", "autoscale-longhorn-v2"))
	}
	named := map[string]*unstructured.Unstructured{}
	for _, one := range objects {
		key := one.GetKind() + "/" + one.GetName()
		if one.GetAPIVersion() == "v1" {
			key = "Server/" + one.GetName()
		}
		named[key] = one
	}
	return named
}

func client(objects map[string]*unstructured.Unstructured) *fake.FakeDynamicClient {
	list := make([]runtime.Object, 0, len(objects))
	for _, one := range objects {
		list = append(list, one)
	}
	return fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		storageNodes: "NodeList", volumes: "VolumeList", replicas: "ReplicaList", engines: "EngineList", settings: "SettingList",
		nodes: "NodeList", pods: "PodList", attachments: "VolumeAttachmentList", deployments: "DeploymentList",
		backups: "BackupList", restores: "RestoreList", fileCopies: "PodVolumeBackupList",
	}, list...)
}

func changes(kube *fake.FakeDynamicClient) []string {
	var verbs []string
	for _, action := range kube.Actions() {
		if verb := action.GetVerb(); verb != "list" && verb != "get" {
			verbs = append(verbs, verb+" "+action.GetResource().Resource)
		}
	}
	return verbs
}

func set(t *testing.T, one *unstructured.Unstructured, value any, fields ...string) {
	t.Helper()
	if err := unstructured.SetNestedField(one.Object, value, fields...); err != nil {
		t.Fatal(err)
	}
}

func refuse(t *testing.T, step string, objects map[string]*unstructured.Unstructured, want string) {
	t.Helper()
	kube := client(objects)
	calls := 0
	hetzner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			calls++
		}
		_ = json.NewEncoder(w).Encode(object{"servers": []object{{"id": 42, "name": target}}})
	}))
	defer hetzner.Close()
	o := operation{kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond}
	err := o.step(context.Background(), step)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s = %v, want %q", step, err, want)
	}
	if got := changes(kube); len(got) > 0 || calls > 0 {
		t.Fatalf("%s refused, but changed %v and sent Hetzner %d changes", step, got, calls)
	}
}

func TestEmptyAndKeep(t *testing.T) {
	kube := client(cluster(false))
	o := operation{kube: kube}
	for _, step := range []struct {
		name string
		use  bool
	}{{"empty", false}, {"keep", true}} {
		if err := o.step(context.Background(), step.name); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		for _, name := range []string{target, other} {
			node, err := kube.Resource(storageNodes).Namespace(longhornNamespace).Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			want := step.use || name == other
			if flag(*node, "spec", "allowScheduling") != want || flag(*node, "spec", "evictionRequested") == want {
				t.Errorf("after %s, %s has the wrong setting: %v", step.name, name, node.Object["spec"])
			}
		}
	}
}

// Longhorn changes its record of the server between reading and writing while copies move.
func TestKeepWorksWhileLonghornMovesCopies(t *testing.T) {
	for step, refused := range map[string]bool{"empty": true, "keep": false} {
		objects := cluster(false)
		if step == "keep" {
			set(t, objects["Node/"+target], false, "spec", "allowScheduling")
			set(t, objects["Node/"+target], true, "spec", "evictionRequested")
		}
		kube := client(objects)
		kube.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
			var patch struct {
				Metadata struct{ UID, ResourceVersion *string }
			}
			if err := json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), &patch); err != nil {
				t.Fatal(err)
			}
			if patch.Metadata.UID == nil {
				t.Errorf("%s does not name the server it means", step)
			}
			if patch.Metadata.ResourceVersion != nil {
				return true, nil, apierrors.NewConflict(storageNodes.GroupResource(), target, errors.New("the object has been modified"))
			}
			return false, nil, nil
		})
		o := operation{kube: kube}
		if err := o.step(context.Background(), step); (err != nil) != refused {
			t.Errorf("%s = %v, refused should be %v", step, err, refused)
		}
	}
}

func TestEmptyRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*testing.T, map[string]*unstructured.Unstructured)
		want   string
	}{
		"a V1 volume": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Volume/idle"], "v1", "spec", "dataEngine")
		}, "not run on V2"},
		"a volume that rebuilds": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Volume/used"], "degraded", "status", "robustness")
		}, "not healthy"},
		"a volume that attaches": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Volume/idle"], "attaching", "status", "state")
		}, "not healthy"},
		"a detached volume without a copy": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c, "Replica/idle-"+other)
		}, "fewer than 3"},
		"a failed copy": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Replica/idle-"+other], "2026-12-02T00:00:00Z", "spec", "failedAt")
		}, "fewer than 3"},
		"a copy that is not ready": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Replica/used-"+other], "", "spec", "healthyAt")
		}, "fewer than 3"},
		"another server that is being emptied": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Node/"+other], true, "spec", "evictionRequested")
		}, "another server"},
		"too few new servers": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c, "Node/prod-worker-3")
		}, "only 2 of the new servers"},
		"a new server without a V2 disk": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Node/prod-worker-3"], "filesystem", "spec", "disks", "v2", "diskType")
		}, "only 2 of the new servers"},
		"a new server that is not ready": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Node/prod-worker-3"].Object["status"].(object)["conditions"] = []any{}
		}, "only 2 of the new servers"},
		"a new server that is almost full": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Node/prod-worker-3"], int64(500), "status", "diskStatus", "v2", "storageAvailable")
		}, "too little free space"},
		// Room to promise: twice (1000 - 100), and the copies need 800 of it.
		"a new server that has promised too much": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Node/prod-worker-3"], int64(1001), "status", "diskStatus", "v2", "storageScheduled")
		}, "may not promise enough space"},
		"a new server that keeps more for itself": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Node/prod-worker-3"], int64(351), "spec", "disks", "v2", "storageReserved")
		}, "may not promise enough space"},
		"a volume of unknown full size": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Volume/idle"], "", "spec", "size")
		}, "full size of a volume is unknown"},
		"an unknown limit": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Setting/storage-over-provisioning-percentage"].Object["value"] = "many"
		}, "may promise is unknown"},
		"no limit": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c, "Setting/storage-over-provisioning-percentage")
		}, "read how much Longhorn may promise"},
		"a volume of unknown size": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c["Volume/idle"].Object["status"].(object), "actualSize")
		}, "size of a volume is unknown"},
		"a copy on a server that is down": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Node/"+other].Object["status"].(object)["conditions"] = []any{}
		}, "fewer than 3"},
		"an unknown server": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c, "Node/"+target)
			delete(c, "Node/"+other)
		}, "no old storage server is left"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(false)
			test.change(t, objects)
			refuse(t, "empty", objects, test.want)
		})
	}
}

func TestDrain(t *testing.T) {
	objects := cluster(true)
	objects["Pod/app"] = pod("app", "ReplicaSet")
	objects["Pod/agent"] = pod("agent", "DaemonSet")
	objects["Pod/engine"] = pod("engine", "InstanceManager")
	kube := client(objects)
	asked := 0
	kube.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			t.Fatalf("created %q", action.GetSubresource())
		}
		asked++
		if asked == 1 {
			return true, nil, apierrors.NewTooManyRequests("another copy has to be ready first", 1)
		}
		name := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
		return true, nil, kube.Tracker().Delete(pods, "apps", name)
	})
	o := operation{kube: kube, node: target, pause: time.Millisecond}
	if err := o.drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, err := kube.Resource(pods).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || asked != 2 {
		t.Fatalf("%d programs left after %d requests", len(list.Items), asked)
	}
	node, err := kube.Resource(nodes).Get(context.Background(), target, metav1.GetOptions{})
	if err != nil || !flag(*node, "spec", "unschedulable") {
		t.Fatalf("the server still takes programs: %v", err)
	}
}

func TestDrainStopsWhenTimeIsUp(t *testing.T) {
	objects := cluster(true)
	set(t, objects["Engine/used-e"], target, "spec", "nodeID")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := operation{kube: client(objects), node: target, pause: time.Millisecond}.drain(ctx)
	if err == nil || !strings.Contains(err.Error(), "1 volumes are still on it") {
		t.Fatalf("drain = %v", err)
	}
}

func TestDrainAndRemoveRefuse(t *testing.T) {
	for name, test := range map[string]struct {
		steps  []string
		change func(*testing.T, map[string]*unstructured.Unstructured)
		want   string
	}{
		"not asked to empty": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Node/"+target] = storageNode(target, true)
		}, "not being emptied"},
		"a copy left": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Replica/left"] = replica("idle", target)
		}, "1 copies are still"},
		"a volume with too few copies": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c, "Replica/idle-prod-worker-2")
		}, "fewer than 3"},
		"a running restore": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Restore/r"] = restore("InProgress")
		}, "restore is running"},
		"a restore in an unknown phase": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Restore/r"] = restore("Something")
		}, "restore is running"},
		"no backups at all": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			delete(c, "Backup/nightly")
		}, "list of backups is empty"},
		"a program without an owner": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Pod/bare"] = pod("bare", "ReplicaSet")
			c["Pod/bare"].SetOwnerReferences(nil)
		}, "not start again"},
		"a declared pool": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Deployment/autoscaler"] = autoscaler("autoscale-longhorn-v2")
		}, "still has the pool"},
		"an autoscaler with old settings": {[]string{"remove"}, func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Deployment/autoscaler"], int64(6), "status", "observedGeneration")
		}, "new settings yet"},
		"an unknown autoscaler": {[]string{"remove"}, func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Deployment/autoscaler"] = autoscaler()
		}, "no pool"},
	} {
		for _, step := range test.steps {
			t.Run(step+" "+name, func(t *testing.T) {
				objects := cluster(true)
				test.change(t, objects)
				refuse(t, step, objects, test.want)
			})
		}
	}
	refuse(t, "all", cluster(true), "not a step")
}

func TestRemoveChecksTheServerAgain(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*testing.T, map[string]*unstructured.Unstructured)
		want   string
	}{
		"not drained": {func(t *testing.T, c map[string]*unstructured.Unstructured) {
			set(t, c["Server/"+target], false, "spec", "unschedulable")
		}, "not drained"},
		"a program left": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["Pod/app"] = pod("app", "ReplicaSet")
		}, "1 programs"},
		"an attached volume": {func(_ *testing.T, c map[string]*unstructured.Unstructured) {
			c["VolumeAttachment/a"] = item("storage.k8s.io/v1", "VolumeAttachment", "", "a", object{"spec": object{"nodeName": target}})
		}, "1 volumes"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			test.change(t, objects)
			kube := client(objects)
			_, err := operation{kube: kube, token: "test", node: target}.checked(context.Background())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("remove = %v, want %q", err, test.want)
			}
			if got := changes(kube); len(got) > 0 {
				t.Errorf("changed %v", got)
			}
		})
	}
}

// An earlier run deleted the server, but Longhorn had not noticed yet.
func TestRemoveFinishesAnEarlierRun(t *testing.T) {
	for name, test := range map[string]struct {
		answer object
		want   string
	}{
		"gone":             {object{"servers": []object{}}, ""},
		"still there":      {object{"servers": []object{{"id": 42, "name": target}}}, "still at Hetzner"},
		"an unclear reply": {object{}, "no list of servers"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			delete(objects, "Server/"+target)
			kube := client(objects)
			refused := 0
			kube.PrependReactor("delete", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
				refused++
				if refused == 1 {
					return true, nil, apierrors.NewForbidden(storageNodes.GroupResource(), target, nil)
				}
				return false, nil, nil
			})
			hetzner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(test.answer)
			}))
			defer hetzner.Close()
			o := operation{kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond}
			err := o.step(context.Background(), "remove")
			if test.want != "" {
				if err == nil || !strings.Contains(err.Error(), test.want) || len(changes(kube)) > 0 {
					t.Fatalf("remove = %v, changed %v", err, changes(kube))
				}
				return
			}
			if err != nil || refused != 2 {
				t.Fatalf("remove = %v after %d requests", err, refused)
			}
		})
	}
}

func TestRemove(t *testing.T) {
	objects := cluster(true)
	set(t, objects["Server/"+target], false, "spec", "unschedulable")
	kube := client(objects)
	var calls []string
	gone := false
	hetzner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("the credential is missing")
		}
		calls = append(calls, r.Method+" "+r.URL.String())
		running := !slices.Contains(calls, "POST /servers/42/actions/shutdown")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/servers":
			_ = json.NewEncoder(w).Encode(object{"servers": []object{{"id": 42, "name": target, "protection": object{"delete": true}}}})
		case r.Method == http.MethodDelete:
			gone = true
		case r.Method == http.MethodGet && gone:
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/load_balancers":
			_ = json.NewEncoder(w).Encode(object{"load_balancers": []object{{}}})
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(object{"server": object{"status": map[bool]string{true: "running", false: "off"}[running]}})
		}
	}))
	defer hetzner.Close()
	o := operation{kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond, linger: 20 * time.Millisecond}
	if err := o.step(context.Background(), "remove"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET /servers?name=" + target, "GET /servers?name=" + target, "GET /load_balancers?per_page=50",
		"GET /servers?name=" + target, "POST /servers/42/actions/change_protection",
		"GET /servers/42", "POST /servers/42/actions/shutdown", "GET /servers/42", "DELETE /servers/42", "GET /servers/42",
	}
	if !slices.Equal(calls, want) {
		t.Errorf("Hetzner was asked %v, want %v", calls, want)
	}
	if got := changes(kube); !slices.Equal(got, []string{"patch nodes", "patch nodes", "patch nodes", "delete nodes", "delete nodes"}) {
		t.Errorf("changed %v in the cluster", got)
	}
}

func TestRemoveChecksTheServerAtHetzner(t *testing.T) {
	for name, answer := range map[string]object{
		"another number": {"servers": []object{{"id": 43, "name": target}}},
		"another name":   {"servers": []object{{"id": 42, "name": other}}},
		"no server":      {"servers": []object{}},
	} {
		t.Run(name, func(t *testing.T) {
			kube := client(cluster(true))
			hetzner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("sent %s", r.Method)
				}
				_ = json.NewEncoder(w).Encode(answer)
			}))
			defer hetzner.Close()
			o := operation{kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client()}
			if err := o.step(context.Background(), "remove"); err == nil || !strings.Contains(err.Error(), "Hetzner") && !strings.Contains(err.Error(), "hetzner") {
				t.Fatalf("remove = %v", err)
			}
			if got := changes(kube); len(got) > 0 {
				t.Errorf("changed %v", got)
			}
		})
	}
}

func TestOnlyOldStorageServers(t *testing.T) {
	for name, want := range map[string]bool{
		target: true, other: true, "prod-worker-1": false, "autoscale-cx43-0123456789abcdef": false,
		"prod-control-plane-1": false, target + "0": false, "autoscale-longhorn-v3-0123": false,
	} {
		if oldServer.MatchString(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}

// A new server that has promised as much as it may with these copies is still fine.
func TestEmptyAcceptsAServerThatThenHasPromisedAll(t *testing.T) {
	objects := cluster(false)
	set(t, objects["Node/prod-worker-3"], int64(1000), "status", "diskStatus", "v2", "storageScheduled")
	if err := (operation{kube: client(objects)}).step(context.Background(), "empty"); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnreadableVolumeSizeRefuses(t *testing.T) {
	for _, size := range []any{nil, "", "many"} {
		volume := unstructured.Unstructured{Object: object{"status": object{"actualSize": size}}}
		if err := (storage{volumes: []unstructured.Unstructured{volume}}).room(target); err == nil || !strings.Contains(err.Error(), "size of a volume") {
			t.Errorf("the size %v: %v", size, err)
		}
	}
}
