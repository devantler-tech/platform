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
	"sync/atomic"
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
		call := r.Method
		if strings.HasSuffix(r.URL.Path, "/shutdown") {
			call = "shutdown"
		}
		seen = append(seen, call)
		calls := slices.Clone(seen)
		lock.Unlock()
		switch {
		case call == failing:
			w.WriteHeader(http.StatusInternalServerError)
		case call+" locked" == failing:
			w.WriteHeader(http.StatusLocked)
		case r.URL.Path == "/servers":
			_ = json.NewEncoder(w).Encode(object{"servers": []object{{"id": 42, "name": target, "protection": object{"delete": true}}}})
		case r.Method == http.MethodGet && failing == "busy after the deletion" && slices.Contains(calls, http.MethodDelete):
			w.WriteHeader(http.StatusTooManyRequests)
		case r.Method == http.MethodGet && slices.Contains(calls, http.MethodDelete):
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/load_balancers":
			_ = json.NewEncoder(w).Encode(object{"load_balancers": []object{{}}})
		case r.Method == http.MethodGet:
			status := "running"
			if slices.Contains(calls, "shutdown") && failing != "never off" {
				status = "off"
			}
			_ = json.NewEncoder(w).Encode(object{"server": object{"status": status}})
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

// outsideAgain says whether the load balancers may use the server.
func outsideAgain(t *testing.T, kube *fake.FakeDynamicClient) bool {
	t.Helper()
	node, err := kube.Resource(nodes).Get(context.Background(), target, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, set := node.GetLabels()[outside]
	return !set
}

// The server may only shut down once no load balancer uses it, and open connections had time.
func TestRemoveLeavesTheLoadBalancersFirst(t *testing.T) {
	direct := object{"type": "server", "server": object{"id": 42}}
	for name, test := range map[string]struct {
		listed object
		want   string
	}{
		"a target":                 {object{"load_balancers": []object{{"targets": []object{direct}}}}, "may still send requests"},
		"a target through a label": {object{"load_balancers": []object{{"targets": []object{{"type": "label_selector", "targets": []object{direct}}}}}}, "may still send requests"},
		"another server":           {object{"load_balancers": []object{{"targets": []object{{"server": object{"id": 43}}}}}}, ""},
		"an unclear reply":         {object{}, "no complete list"},
		"an empty list":            {object{"load_balancers": []object{}}, "no complete list"},
		"a second page": {object{
			"load_balancers": []object{{}}, "meta": object{"pagination": object{"next_page": 2}},
		}, "no complete list"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := cluster(true)
			set(t, objects["Server/"+target], false, "spec", "unschedulable")
			kube := client(objects)
			behind, calls := provider(t, "")
			// A request that ran out of time can still arrive after the server is open again.
			var first sync.Once
			var asked, stopped atomic.Int64
			hetzner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/load_balancers" {
					first.Do(func() {
						if outsideAgain(t, kube) {
							t.Error("asked before the server had its label")
						}
					})
					asked.Store(time.Now().UnixNano())
					_ = json.NewEncoder(w).Encode(test.listed)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/shutdown") {
					stopped.Store(time.Now().UnixNano())
				}
				behind.Config.Handler.ServeHTTP(w, r)
			}))
			defer hetzner.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			const linger = 30 * time.Millisecond
			o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond, linger: linger}
			err := o.step(ctx, "remove")
			if test.want == "" {
				waited := time.Duration(stopped.Load() - asked.Load())
				if err != nil || waited < linger || !slices.Contains(calls(), http.MethodDelete) {
					t.Fatalf("remove = %v, shut down after %v, %v", err, waited, calls())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("remove = %v, want %q", err, test.want)
			}
			if slices.Contains(calls(), "shutdown") || slices.Contains(calls(), http.MethodDelete) || closed(t, kube) || !outsideAgain(t, kube) {
				t.Errorf("Hetzner was asked %v, closed = %v", calls(), closed(t, kube))
			}
		})
	}
}

// A run that ends during the shutdown leaves the server closed: it may turn off any moment.
func TestRemoveStoppedDuringTheShutdown(t *testing.T) {
	kube := client(cluster(true))
	behind, calls := provider(t, "never off")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hetzner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/servers/42" && slices.Contains(calls(), "shutdown") {
			cancel()
		}
		behind.Config.Handler.ServeHTTP(w, r)
	}))
	defer hetzner.Close()
	o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond, linger: 300 * time.Millisecond}
	err := o.step(ctx, "remove")
	if err == nil || !strings.Contains(err.Error(), "not deleted yet") || slices.Contains(calls(), http.MethodDelete) || !closed(t, kube) || outsideAgain(t, kube) {
		t.Fatalf("remove = %v after %v", err, calls())
	}
}

// The deletion failed after the shutdown, and the next run stops before it gets that far.
func TestALaterRunDoesNotOpenAServerThatWasShutDown(t *testing.T) {
	objects := cluster(true)
	set(t, objects["Server/"+target], false, "spec", "unschedulable")
	kube := client(objects)
	hetzner, calls := provider(t, http.MethodDelete+" locked")
	o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond, linger: 20 * time.Millisecond}
	if err := o.step(context.Background(), "remove"); err == nil || !slices.Contains(calls(), "shutdown") {
		t.Fatalf("remove = %v after %v", err, calls())
	}
	o.now = func() time.Time { return noon().Add(-9 * time.Hour) }
	if err := o.step(context.Background(), "remove"); err == nil || !strings.Contains(err.Error(), "nightly backup") {
		t.Fatalf("the second run = %v", err)
	}
	if !closed(t, kube) || outsideAgain(t, kube) {
		t.Errorf("closed = %v, gets requests = %v", closed(t, kube), outsideAgain(t, kube))
	}
}

// An empty server that hangs while it shuts down must not block the deploys.
func TestRemoveDeletesAServerThatDoesNotTurnOff(t *testing.T) {
	kube := client(cluster(true))
	hetzner, calls := provider(t, "never off")
	o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond, linger: 20 * time.Millisecond}
	if err := o.step(context.Background(), "remove"); err != nil {
		t.Fatal(err)
	}
	if got := calls(); !slices.Contains(got, "shutdown") || slices.Index(got, "shutdown") > slices.Index(got, http.MethodDelete) {
		t.Errorf("Hetzner was asked %v", got)
	}
}

// Somebody else may keep a server out of the load balancers for a reason.
func TestReopenLeavesALabelOfSomebodyElse(t *testing.T) {
	objects := cluster(true)
	objects["Server/"+target].SetLabels(map[string]string{outside: ""})
	objects["Server/"+target].SetAnnotations(map[string]string{ours: "true"})
	kube := client(objects)
	if err := (operation{kube: kube, node: target, pause: time.Millisecond}).reopen(context.Background()); err != nil {
		t.Fatal(err)
	}
	if closed(t, kube) || outsideAgain(t, kube) {
		t.Errorf("closed = %v, without the label = %v", closed(t, kube), outsideAgain(t, kube))
	}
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
		"a refused deletion":         {failing: http.MethodDelete + " locked", closed: true, asked: true, want: "not deleted"},
		"a refused shutdown":         {failing: "shutdown locked", want: "not deleted"},
		"an unclear shutdown":        {failing: "shutdown", closed: true, want: "500"},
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
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			o := operation{now: noon, kube: kube, hetzner: hetzner.URL, token: "test", client: hetzner.Client(), pause: time.Millisecond}
			err := o.step(ctx, "remove")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("remove = %v, want %q", err, test.want)
			}
			if !slices.Contains(changes(kube), "patch nodes") {
				t.Fatal("the server was never closed, so the test shows nothing")
			}
			if outsideAgain(t, kube) == test.closed && test.failing != "" {
				t.Errorf("requests from outside come again: %v", !test.closed)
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
