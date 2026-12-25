package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (f *fake) health(context.Context) (health, error) { return f.now, nil }

func (f *fake) attached(context.Context, string) (int, error) { return f.disks, nil }

func (f *fake) drain(_ context.Context, name string) error {
	f.calls = append(f.calls, "drain "+name)
	f.nodes[2].closed = true
	if f.afterDrain != nil {
		f.afterDrain(f)
	}
	return f.drainError
}

func (f *fake) open(ctx context.Context, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.calls = append(f.calls, "open "+name)
	if f.openError == nil {
		f.nodes[2].closed = false
	}
	if f.afterOpen != nil {
		f.afterOpen(f)
	}
	return f.openError
}

func (f *fake) restart(_ context.Context, s server) error {
	f.calls = append(f.calls, "restart "+s.name)
	if f.afterReboot != nil {
		f.afterReboot(f)
	}
	return f.rebootError
}

func healthy() health {
	return health{
		databases:    []database{{name: "a/db", instances: 3, ready: 3, healthy: true, primaryReady: true, primaryNode: "prod-worker-1"}},
		statefulSets: []statefulSet{{"a/set", 3, 3}},
		volumes:      []volume{{"pvc-1", "healthy", 3}},
		pluginReady:  true,
	}
}

// comeBack is what Talos and Kubernetes show after a good restart.
func comeBack(f *fake) {
	restart(f)
	f.nodes[2].boot = "2"
}

// newRestartFake is a repaired server in a healthy cluster.
func newRestartFake(t *testing.T) *fake {
	f := newFake(t)
	f.settings[target] = f.settings["prod-control-plane-1"]
	f.nodes[2].boot = "1"
	f.now, f.afterReboot = healthy(), comeBack
	return f
}

func restartTarget(o operation) error { return o.restart(context.Background(), target) }

func TestRestartEmptiesRestartsOnceAndOpens(t *testing.T) {
	for name, change := range map[string]func(*fake){
		"answered":        func(*fake) {},
		"answer was lost": func(f *fake) { f.rebootError = errLeaky },
		"one member absent": func(f *fake) {
			f.afterDrain = func(f *fake) { f.now.databases[0].ready, f.now.statefulSets[0].ready = 2, 2 }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestartFake(t)
			change(f)
			f.afterReboot = func(f *fake) { comeBack(f); f.now = healthy() }
			code, out := operate(t, f, restartTarget)
			if code != 0 || !slices.Equal(f.calls, []string{"drain " + target, "restart " + target, "open " + target}) ||
				!strings.HasSuffix(out, "everything is healthy\n") {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}

func TestRestartRefusesAnUnhealthyStart(t *testing.T) {
	for name, breakIt := range map[string]func(*fake){
		"server missing":  func(f *fake) { f.nodes = f.nodes[:2] },
		"not ready":       func(f *fake) { f.nodes[2].ready = false },
		"already closed":  func(f *fake) { f.nodes[2].closed = true },
		"control plane":   func(f *fake) { f.nodes[2].controlPlane = true },
		"unreadable":      func(f *fake) { delete(f.settings, target) },
		"still signed in": func(f *fake) { f.settings[target] = f.settings["prod-worker-1"] },
		"pending change": func(f *fake) {
			s := f.settings[target]
			s.saved = f.settings["prod-worker-1"].saved
			f.settings[target] = s
		},
		"another is down":  func(f *fake) { f.nodes[1].ready = false },
		"another is shut":  func(f *fake) { f.nodes[1].closed = true },
		"plugin":           func(f *fake) { f.now.pluginReady = false },
		"database phase":   func(f *fake) { f.now.databases[0].healthy = false },
		"database member":  func(f *fake) { f.now.databases[0].ready = 2 },
		"database primary": func(f *fake) { f.now.databases[0].primaryReady = false },
		"shared server":    func(f *fake) { f.now.databases[0].sharesServer = true },
		"set member":       func(f *fake) { f.now.statefulSets[0].ready = 2 },
		"volume":           func(f *fake) { f.now.volumes[0].robustness = "degraded" },
		"single copy":      func(f *fake) { f.now.volumes[0].copies = 1 },
		"no databases":     func(f *fake) { f.now.databases = nil },
		"no sets":          func(f *fake) { f.now.statefulSets = nil },
		"no volumes":       func(f *fake) { f.now.volumes = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestartFake(t)
			breakIt(f)
			if code, out := operate(t, f, restartTarget); code != 1 || len(f.calls) != 0 || !strings.Contains(out, "nothing changed") {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}

// A wait that never succeeds runs for minutes, so these cases end it by
// cancelling, which also proves that a cancelled run opens the server again.
func TestRestartOpensAgainWhenTheServerCannotBeEmptied(t *testing.T) {
	for name, breakIt := range map[string]func(*fake){
		"drain fails":     func(f *fake) { f.drainError = errLeaky },
		"disk stays":      func(f *fake) { f.disks = 1 },
		"primary stays":   func(f *fake) { f.now.databases[0].primaryNode = target },
		"no primary":      func(f *fake) { f.now.databases[0].primaryReady = false },
		"two members out": func(f *fake) { f.now.databases[0].ready = 1 },
		"set loses two":   func(f *fake) { f.now.statefulSets[0].ready = 1 },
		"volume degraded": func(f *fake) { f.now.volumes[0].robustness = "degraded" },
		"plugin gone":     func(f *fake) { f.now.pluginReady = false },
		"another down":    func(f *fake) { f.nodes[1].ready = false },
		"was restarted":   restart,
		"was exchanged":   func(f *fake) { f.nodes[2].hardware = "d" },
		"was opened":      func(f *fake) { f.nodes[2].closed = false },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestartFake(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.afterDrain = func(f *fake) {
				breakIt(f)
				if f.notServing() {
					cancel()
				}
			}
			code, out := operate(t, f, func(o operation) error { return o.restart(ctx, target) })
			if code != 1 || !slices.Equal(f.calls, []string{"drain " + target, "open " + target}) || !strings.Contains(out, "was not restarted and is open again") {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
			f = newRestartFake(t)
			f.drainError, f.openError = errLeaky, errLeaky
			if code, out := operate(t, f, restartTarget); code != 3 || !strings.Contains(out, "still closed") {
				t.Fatalf("exit %d, output:\n%s", code, out)
			}
		})
	}
}

// notServing tells whether the program will wait for a better state.
func (f *fake) notServing() bool {
	return f.disks != 0 || f.now.serving(target) != "" || !f.nodes[1].ready
}

func TestRestartReportsABadReturn(t *testing.T) {
	for name, tc := range map[string]struct {
		after func(*fake)
		calls int
		says  string
	}{
		"same start":           {func(*fake) {}, 2, "did not come back"},
		"no answer":            {func(f *fake) { delete(f.settings, target) }, 2, "did not come back"},
		"Kubernetes is behind": {restart, 2, "did not come back"},
		"not ready":            {func(f *fake) { comeBack(f); f.nodes[2].ready = false }, 2, "did not come back"},
		"another machine":      {func(f *fake) { comeBack(f); f.nodes[2].hardware = "d" }, 2, "did not come back"},
		"cannot be opened":     {func(f *fake) { comeBack(f); f.openError = errLeaky }, 3, "still closed"},
		"sign-in is back": {func(f *fake) {
			s := f.settings["prod-worker-1"]
			s.boot = "2"
			f.settings[target] = s
			f.nodes[2].boot = "2"
		}, 3, "restart no other"},
		"database stays broken": {func(f *fake) { comeBack(f); f.now.databases[0].ready = 2 }, 3, "restart no other"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestartFake(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.afterReboot = func(f *fake) {
				tc.after(f)
				if tc.calls == 2 {
					cancel()
				}
			}
			f.afterOpen = func(f *fake) { cancel() }
			code, out := operate(t, f, func(o operation) error { return o.restart(ctx, target) })
			if code != 3 || len(f.calls) != tc.calls || strings.Count(strings.Join(f.calls, "\n"), "restart") != 1 || !strings.Contains(out, tc.says) {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}

func object(namespace, name string, fields map[string]any) unstructured.Unstructured {
	fields["metadata"] = map[string]any{"namespace": namespace, "name": name}
	return unstructured.Unstructured{Object: fields}
}

func member(name, node, ready string) unstructured.Unstructured {
	pod := object("a", name, map[string]any{
		"spec":   map[string]any{"nodeName": node},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
	})
	pod.SetLabels(map[string]string{databaseLabel: "db"})
	return pod
}

func TestDatabasesCountsReadyMembers(t *testing.T) {
	cluster := object("a", "db", map[string]any{
		"spec":   map[string]any{"instances": int64(3)},
		"status": map[string]any{"phase": "Cluster in healthy state", "currentPrimary": "db-1"},
	})
	other := member("db-9", "n9", "True")
	other.SetNamespace("b")
	for name, tc := range map[string]struct {
		pods []unstructured.Unstructured
		want database
	}{
		"apart":         {[]unstructured.Unstructured{member("db-1", "n1", "True"), member("db-2", "n2", "True"), other}, database{ready: 2, primaryReady: true, primaryNode: "n1"}},
		"together":      {[]unstructured.Unstructured{member("db-1", "n1", "True"), member("db-2", "n1", "True")}, database{ready: 2, primaryReady: true, primaryNode: "n1", sharesServer: true}},
		"primary fails": {[]unstructured.Unstructured{member("db-1", "n1", "False"), member("db-2", "n2", "True")}, database{ready: 1}},
	} {
		tc.want.name, tc.want.instances, tc.want.healthy = "a/db", 3, true
		if got := databases([]unstructured.Unstructured{cluster}, tc.pods); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

func TestSetsAndVolumesNameWhatIsMissing(t *testing.T) {
	sets := statefulSets([]unstructured.Unstructured{
		object("a", "none", map[string]any{"spec": map[string]any{"replicas": int64(2)}, "status": map[string]any{}}),
		object("a", "all", map[string]any{"spec": map[string]any{"replicas": int64(1)}, "status": map[string]any{"readyReplicas": int64(1)}}),
	})
	if !slices.Equal(sets, []statefulSet{{"a/none", 2, 0}, {"a/all", 1, 1}}) {
		t.Errorf("got %+v", sets)
	}
	state := func(name, state, robustness string) unstructured.Unstructured {
		return object("l", name, map[string]any{"spec": map[string]any{"numberOfReplicas": int64(3)}, "status": map[string]any{"state": state, "robustness": robustness}})
	}
	volumes := attachedVolumes([]unstructured.Unstructured{state("on", "attached", "healthy"), state("off", "detached", "unknown"), state("busy", "attaching", "unknown")})
	if !slices.Equal(volumes, []volume{{"on", "healthy", 3}, {"busy", "unknown", 3}}) {
		t.Errorf("got %+v", volumes)
	}
}

// The real kubectl must get exactly these arguments: no --force, no
// --disable-eviction, and Longhorn's instance managers left in place.
func TestDrainArguments(t *testing.T) {
	directory := t.TempDir()
	log := filepath.Join(directory, "log")
	if err := os.WriteFile(filepath.Join(directory, "kubectl"), []byte("#!/bin/sh\necho \"$*\" >>'"+log+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+":"+os.Getenv("PATH"))
	p := &production{}
	if err := p.drain(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	if err := p.open(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(log)
	want := "--context=admin@prod drain prod-worker-3 --ignore-daemonsets --delete-emptydir-data --pod-selector=longhorn.io/component!=instance-manager --timeout=15m\n" +
		"--context=admin@prod uncordon prod-worker-3\n"
	if err != nil || string(got) != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

type rebootMachine struct {
	machine.MachineServiceClient
	requests []*machine.RebootRequest
}

func (r *rebootMachine) Reboot(_ context.Context, request *machine.RebootRequest, _ ...grpc.CallOption) (*machine.RebootResponse, error) {
	r.requests = append(r.requests, request)
	return nil, errLeaky
}

func TestRestartAsksOnceForANormalRestart(t *testing.T) {
	api := &rebootMachine{}
	err := (&production{talos: &talos.Client{MachineClient: api}}).restart(context.Background(), server{address: "10.0.0.3"})
	if err != errServer || len(api.requests) != 1 || api.requests[0].Mode != machine.RebootRequest_DEFAULT {
		t.Fatalf("got %v, %v", err, api.requests)
	}
}

func TestEachRestartHasOneServer(t *testing.T) {
	for name, worker := range restartable {
		if removable[removePrefix+strings.TrimPrefix(name, restartPrefix)] != worker {
			t.Errorf("%s restarts %s", name, worker)
		}
	}
	if len(restartable) != 3 {
		t.Errorf("got %v", restartable)
	}
}
