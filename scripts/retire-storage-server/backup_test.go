package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func restore(phase string) *unstructured.Unstructured {
	return item("velero.io/v1", "Restore", veleroNamespace, "r", object{"status": object{"phase": phase}})
}

// fileCopy is Velero's copy of one volume of a program.
func fileCopy(backup, pod, volume, phase string) *unstructured.Unstructured {
	return item("velero.io/v1", "PodVolumeBackup", veleroNamespace, backup+"-"+pod+"-"+volume, object{
		"metadata": object{"labels": object{"velero.io/backup-uid": "uid-" + backup}},
		"spec":     object{"pod": object{"uid": "uid-" + pod}, "volume": volume},
		"status":   object{"phase": phase},
	})
}

// withClaims gives a program a volume for each name, and one that is no claim.
func withClaims(pod *unstructured.Unstructured, names ...string) *unstructured.Unstructured {
	list := []any{object{"name": "scratch", "emptyDir": object{}}}
	for _, name := range names {
		list = append(list, object{"name": name, "persistentVolumeClaim": object{"claimName": name}})
	}
	pod.Object["spec"].(object)["volumes"] = list
	return pod
}

func database(name, role, node string) *unstructured.Unstructured {
	one := withClaims(pod(name, "Cluster"), "pgdata")
	one.SetLabels(map[string]string{"cnpg.io/podRole": "instance", "cnpg.io/cluster": "db", "cnpg.io/instanceRole": role})
	one.Object["spec"].(object)["nodeName"] = node
	return one
}

// evictions lets every eviction succeed and tells which programs were moved.
func evictions(kube *fake.FakeDynamicClient) *[]string {
	var moved []string
	kube.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
		moved = append(moved, name)
		return true, nil, kube.Tracker().Delete(pods, action.GetNamespace(), name)
	})
	return &moved
}

// We must be able to work during a backup, but not take a program away from under its copy.
func TestDrainDuringABackup(t *testing.T) {
	app := func() *unstructured.Unstructured { return withClaims(pod("app", "StatefulSet"), "a", "b") }
	for name, test := range map[string]struct {
		pod    *unstructured.Unstructured
		copies []*unstructured.Unstructured
		phase  string // of the backup
		moves  bool
	}{
		"no claim":                  {pod: withClaims(pod("app", "ReplicaSet")), moves: true},
		"no copy yet":               {pod: app()},
		"one of two copies":         {pod: app(), copies: []*unstructured.Unstructured{fileCopy("nightly", "app", "a", "Completed")}},
		"a copy that runs":          {pod: app(), copies: []*unstructured.Unstructured{fileCopy("nightly", "app", "a", "Completed"), fileCopy("nightly", "app", "b", "InProgress")}},
		"a failed copy":             {pod: app(), copies: []*unstructured.Unstructured{fileCopy("nightly", "app", "a", "Completed"), fileCopy("nightly", "app", "b", "Failed")}},
		"both copies":               {pod: app(), copies: []*unstructured.Unstructured{fileCopy("nightly", "app", "a", "Completed"), fileCopy("nightly", "app", "b", "Completed")}, moves: true},
		"copies of another backup":  {pod: app(), copies: []*unstructured.Unstructured{fileCopy("older", "app", "a", "Completed"), fileCopy("older", "app", "b", "Completed")}},
		"copies of another program": {pod: app(), copies: []*unstructured.Unstructured{fileCopy("nightly", "app-1", "a", "Completed"), fileCopy("nightly", "app-1", "b", "Completed")}},
		"an unknown copy of a volume that is no claim": {
			pod: withClaims(pod("app", "ReplicaSet")), copies: []*unstructured.Unstructured{fileCopy("nightly", "app", "scratch", "Something")},
		},
		"an ephemeral claim": {pod: func() *unstructured.Unstructured {
			one := pod("app", "ReplicaSet")
			one.Object["spec"].(object)["volumes"] = []any{object{"name": "a", "ephemeral": object{}}}
			return one
		}()},
		"a helper of Velero": {pod: func() *unstructured.Unstructured {
			one := pod("app", "PodVolumeBackup")
			one.SetNamespace(veleroNamespace)
			return one
		}()},
		"an ended backup":            {pod: app(), phase: "PartiallyFailed", moves: true},
		"uploads that still run":     {pod: app(), phase: "WaitingForPluginOperations"},
		"a backup in an odd phase":   {pod: app(), phase: "Something"},
		"a backup without any phase": {pod: app(), phase: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			switch test.phase {
			case "":
				set(t, objects["Backup/nightly"], "InProgress", "status", "phase")
			case "none":
				delete(objects["Backup/nightly"].Object, "status")
			default:
				set(t, objects["Backup/nightly"], test.phase, "status", "phase")
			}
			objects["Pod/app"] = test.pod
			objects["Pod/free"] = pod("free", "ReplicaSet")
			for _, one := range test.copies {
				objects["PodVolumeBackup/"+one.GetName()] = one
			}
			kube := client(objects)
			moved := evictions(kube)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The third round shows that the program is not asked for later either.
			rounds := 0
			kube.PrependReactor("list", "volumeattachments", func(clienttesting.Action) (bool, runtime.Object, error) {
				if rounds++; rounds == 3 {
					cancel()
				}
				return false, nil, nil
			})
			err := operation{kube: kube, node: target, pause: time.Millisecond}.drain(ctx)
			if (err == nil) != test.moves || slices.Contains(*moved, "app") != test.moves || !slices.Contains(*moved, "free") {
				t.Fatalf("drain = %v, moved %v", err, *moved)
			}
		})
	}
}

// The program moves in the same run once its copy is complete.
func TestDrainMovesAProgramAfterItsCopy(t *testing.T) {
	objects := cluster(true)
	set(t, objects["Backup/nightly"], "InProgress", "status", "phase")
	objects["Pod/app"] = withClaims(pod("app", "StatefulSet"), "a")
	objects["PodVolumeBackup/a"] = fileCopy("nightly", "app", "a", "InProgress")
	kube := client(objects)
	moved := evictions(kube)
	rounds := 0
	kube.PrependReactor("list", "volumeattachments", func(clienttesting.Action) (bool, runtime.Object, error) {
		if rounds++; rounds == 2 {
			if len(*moved) > 0 {
				t.Error("moved during its copy")
			}
			if err := kube.Tracker().Update(fileCopies, fileCopy("nightly", "app", "a", "Completed"), veleroNamespace); err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := (operation{kube: kube, node: target, pause: time.Millisecond}).drain(ctx); err != nil || !slices.Equal(*moved, []string{"app"}) {
		t.Fatalf("drain = %v, moved %v", err, *moved)
	}
}

func TestDrainStopsWhenABackupCannotBeRead(t *testing.T) {
	for _, resource := range []string{"backups", "restores", "podvolumebackups"} {
		objects := cluster(true)
		set(t, objects["Backup/nightly"], "InProgress", "status", "phase")
		kube := client(objects)
		kube.PrependReactor("list", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("no answer")
		})
		err := operation{kube: kube, node: target, pause: time.Millisecond}.drain(context.Background())
		if err == nil || !strings.Contains(err.Error(), "no answer") || len(changes(kube)) > 0 {
			t.Errorf("%s: drain = %v, changed %v", resource, err, changes(kube))
		}
	}
}

// Closing the server makes the operator switch the main copy, which removes files.
func TestDrainClosesOnlyAfterTheDatabaseIsCopied(t *testing.T) {
	const elsewhere = "prod-worker-1"
	saved := func(names ...string) []*unstructured.Unstructured {
		var list []*unstructured.Unstructured
		for _, name := range names {
			list = append(list, fileCopy("nightly", name, "pgdata", "Completed"))
		}
		return list
	}
	for name, test := range map[string]struct {
		main, second string // where they run
		copies       []*unstructured.Unstructured
		phase        string
		closes       bool
	}{
		"the main copy is not saved":   {target, elsewhere, saved("db-2"), "InProgress", false},
		"the second copy is not saved": {target, elsewhere, saved("db-1"), "InProgress", false},
		"both are saved":               {target, elsewhere, saved("db-1", "db-2"), "InProgress", true},
		"the main copy is elsewhere":   {elsewhere, target, nil, "InProgress", true},
		"no backup runs":               {target, elsewhere, nil, "Completed", true},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			set(t, objects["Server/"+target], false, "spec", "unschedulable")
			set(t, objects["Backup/nightly"], test.phase, "status", "phase")
			objects["Pod/db-1"] = database("db-1", "primary", test.main)
			objects["Pod/db-2"] = database("db-2", "replica", test.second)
			// Another database on the server with its main copy elsewhere does not matter.
			objects["Pod/x-1"] = database("x-1", "replica", target)
			objects["Pod/x-1"].SetLabels(map[string]string{"cnpg.io/podRole": "instance", "cnpg.io/cluster": "x", "cnpg.io/instanceRole": "replica"})
			for _, one := range test.copies {
				objects["PodVolumeBackup/"+one.GetName()] = one
			}
			kube := client(objects)
			evictions(kube)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Three looks at the databases, or one round after the server was closed.
			looks := 0
			kube.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if !action.(clienttesting.ListAction).GetListRestrictions().Labels.Empty() {
					if looks++; looks == 3 {
						cancel()
					}
				}
				return false, nil, nil
			})
			kube.PrependReactor("list", "volumeattachments", func(clienttesting.Action) (bool, runtime.Object, error) {
				cancel()
				return false, nil, nil
			})
			err := operation{kube: kube, node: target, pause: time.Millisecond}.drain(ctx)
			if closed(t, kube) != test.closes || !test.closes && (err == nil || !strings.Contains(err.Error(), "not copied a database")) {
				t.Fatalf("drain = %v, closed = %v", err, closed(t, kube))
			}
		})
	}
}

// A backup makes a volume of its own for a moment. It has one copy.
func TestATemporaryVolumeOfABackupIsNoReasonToRefuse(t *testing.T) {
	for namespace, fine := range map[string]bool{veleroNamespace: true, "apps": false} {
		objects := cluster(true)
		objects["Volume/temporary"] = longhorn("Volume", "temporary", object{
			"spec":   object{"dataEngine": "v2", "size": "400"},
			"status": object{"state": "attaching", "kubernetesStatus": object{"namespace": namespace}},
		})
		if err := (operation{kube: client(objects), node: target}).emptied(context.Background()); (err == nil) != fine {
			t.Errorf("in %s: %v", namespace, err)
		}
	}
}
