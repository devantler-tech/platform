package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// provider stands in for Hetzner. It fails the calls with the given method.
func provider(t *testing.T, failing string) (*httptest.Server, func() []string) {
	t.Helper()
	// A request that ran out of time can still be counted while the test reads the list.
	var lock sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		seen = append(seen, r.Method)
		calls := slices.Clone(seen)
		lock.Unlock()
		switch {
		case r.Method == failing:
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method+" locked" == failing:
			w.WriteHeader(http.StatusLocked)
		case r.URL.Path == "/servers":
			_ = json.NewEncoder(w).Encode(object{"servers": []object{{"id": 42, "name": target, "protection": object{"delete": true}}}})
		case r.Method == http.MethodGet && failing == "busy after the deletion" && slices.Contains(calls, http.MethodDelete):
			w.WriteHeader(http.StatusTooManyRequests)
		case r.Method == http.MethodGet && slices.Contains(calls, http.MethodDelete):
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		lock.Lock()
		defer lock.Unlock()
		return slices.Clone(seen)
	}
}

func closed(t *testing.T, kube *fake.FakeDynamicClient) bool {
	t.Helper()
	node, err := kube.Resource(nodes).Get(context.Background(), target, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return flag(*node, "spec", "unschedulable")
}

// A deploy fails while a server is closed, so a run that stops must not leave it so.
func TestAStoppedRemovalOpensTheServerAgain(t *testing.T) {
	for name, test := range map[string]struct {
		eviction error
		failing  string
		closed   bool
		asked    bool // to delete the server
		want     string
	}{
		"a program that cannot move": {eviction: errors.New("two budgets"), want: "two budgets"},
		"no time left":               {want: "still on it"},
		"Hetzner keeps the server":   {failing: http.MethodPost, want: "500"},
		"an unclear deletion":        {failing: http.MethodDelete, closed: true, asked: true, want: "500"},
		"a refused deletion":         {failing: http.MethodDelete + " locked", want: "not deleted", asked: true},
		"no answer after it":         {failing: "busy after the deletion", closed: true, asked: true, want: "not confirmed gone"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			set(t, objects["Server/"+target], false, "spec", "unschedulable")
			if test.failing == "" {
				objects["Pod/app"] = pod("app", "ReplicaSet")
			}
			kube := client(objects)
			kube.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, test.eviction
			})
			hetzner, calls := provider(t, test.failing)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond}
			err := o.step(ctx, "remove")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("remove = %v, want %q", err, test.want)
			}
			if !slices.Contains(changes(kube), "patch nodes") {
				t.Fatal("the server was never closed, so the test shows nothing")
			}
			if closed(t, kube) != test.closed || slices.Contains(calls(), http.MethodDelete) != test.asked {
				t.Errorf("closed = %v after %v", closed(t, kube), calls())
			}
		})
	}
}

// Somebody may have closed a sick server. A stopped removal must not open it.
func TestAStoppedRemovalLeavesAServerClosedThatWasClosed(t *testing.T) {
	objects := cluster(true)
	set(t, objects["Server/"+target], true, "spec", "unschedulable")
	objects["Pod/app"] = pod("app", "ReplicaSet")
	kube := client(objects)
	kube.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("two budgets")
	})
	hetzner, _ := provider(t, "")
	o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond}
	if err := o.step(context.Background(), "remove"); err == nil || !closed(t, kube) {
		t.Fatalf("remove = %v, closed = %v", err, closed(t, kube))
	}
}

// A short fault of the cluster may be what stopped the run, so one try is not enough.
func TestReopenTriesAgain(t *testing.T) {
	objects := cluster(true)
	objects["Server/"+target].SetAnnotations(map[string]string{ours: "true"})
	kube := client(objects)
	faults := 2
	kube.PrependReactor("get", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		faults--
		return faults >= 0, nil, errors.New("no answer")
	})
	o := operation{kube: kube, node: target, pause: time.Millisecond}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := o.reopen(ended); err != nil || closed(t, kube) {
		t.Fatalf("reopen = %v", err)
	}
}

func TestKeepOpensOnlyWhatThisProgramClosed(t *testing.T) {
	for name, mine := range map[string]bool{"closed by this program": true, "closed by someone else": false} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			if mine {
				objects["Server/"+target].SetAnnotations(map[string]string{ours: "true"})
			}
			kube := client(objects)
			if err := (operation{now: noon, kube: kube}).step(context.Background(), "keep"); err != nil {
				t.Fatal(err)
			}
			if closed(t, kube) == mine {
				t.Errorf("closed = %v", closed(t, kube))
			}
		})
	}
}

// The program that moved last takes its volume along, which is not healthy right away.
func TestRemoveWaitsForVolumesThatMove(t *testing.T) {
	objects := cluster(true)
	set(t, objects["Server/"+target], false, "spec", "unschedulable")
	kube := client(objects)
	state := func(value string) {
		// A handler may not use the client itself, only what is behind it.
		current, err := kube.Tracker().Get(volumes, longhornNamespace, "used")
		if err != nil {
			t.Fatal(err)
		}
		volume := current.(*unstructured.Unstructured).DeepCopy()
		set(t, volume, value, "status", "state")
		if err := kube.Tracker().Update(volumes, volume, longhornNamespace); err != nil {
			t.Fatal(err)
		}
	}
	reads := -1
	kube.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetResource() == nodes && reads < 0 {
			reads = 0
			state("attaching")
		}
		return false, nil, nil
	})
	kube.PrependReactor("list", "volumes", func(clienttesting.Action) (bool, runtime.Object, error) {
		if reads >= 0 {
			if reads++; reads == 4 {
				state("attached")
			}
		}
		return false, nil, nil
	})
	hetzner, calls := provider(t, "")
	o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond}
	if err := o.step(context.Background(), "remove"); err != nil {
		t.Fatal(err)
	}
	if reads < 4 || !slices.Contains(calls(), http.MethodDelete) {
		t.Fatalf("%d reads, asked Hetzner %v", reads, calls())
	}
}

func TestRemoveAvoidsTheNightlyBackup(t *testing.T) {
	for clock, allowed := range map[string]bool{"01:29": true, "01:30": false, "05:44": false, "05:45": true} {
		at, err := time.Parse("15:04", clock)
		if err != nil {
			t.Fatal(err)
		}
		o := operation{now: func() time.Time { return at }, kube: client(cluster(true))}
		if err := o.idleBackups(context.Background()); (err == nil) != allowed {
			t.Errorf("at %s: %v", clock, err)
		}
	}
}
