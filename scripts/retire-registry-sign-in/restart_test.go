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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (f *fake) health(context.Context) (health, error) { return f.now, nil }

func (f *fake) busyWorkers(context.Context) (int, error) {
	if f.onBusy != nil {
		f.onBusy(f)
	}
	return f.busy, f.busyError
}

func (f *fake) attached(context.Context, string) (int, error) { return f.disks, nil }

func (f *fake) immovable(context.Context, string) (string, error) { return f.stuck, f.stuckError }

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
		f.nodes[2].closed = f.closedAgain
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
		deployments:  []deployment{{"a/up", 2, 2}, {"a/down", 1, 0}},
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
		"a budget holds":   func(f *fake) { f.stuck = "a/db-1" },
		"budgets unread":   func(f *fake) { f.stuckError = errLeaky },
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
			f = newRestartFake(t)
			f.drainError, f.closedAgain = errLeaky, true
			if code, out := operate(t, f, restartTarget); code != 3 || !strings.Contains(out, "still closed") {
				t.Fatalf("closed again: exit %d, output:\n%s", code, out)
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
		"closed again":          {func(f *fake) { comeBack(f); f.closedAgain = true }, 3, "still closed"},
		"program stays down":    {func(f *fake) { comeBack(f); f.now.deployments = []deployment{{"a/up", 2, 1}} }, 3, "Deployment a/up has fewer pods than before"},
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
			f.afterOpen = func(*fake) { cancel() }
			code, out := operate(t, f, func(o operation) error { return o.restart(ctx, target) })
			if code != 3 || len(f.calls) != tc.calls || strings.Count(strings.Join(f.calls, "\n"), "restart") != 1 || !strings.Contains(out, tc.says) {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}

// A run must end, and stay ended, before the server is touched.
func TestRestartWaitsForAGapBetweenAgentRuns(t *testing.T) {
	f := newRestartFake(t)
	readings := 0
	f.onBusy = func(f *fake) {
		readings++
		if len(f.calls) != 0 {
			t.Error("the server was touched before the gap")
		}
		// One run ends, and another starts just before the gap is long enough.
		f.busy = 0
		if readings <= 3 || readings == quietReadings+3 {
			f.busy = 1
		}
	}
	if code, out := operate(t, f, restartTarget); code != 0 || readings != 2*quietReadings+3 {
		t.Fatalf("exit %d after %d readings, output:\n%s", code, readings, out)
	}
	for want, breakIt := range map[string]func(*fake){
		"an agent run is active":              func(f *fake) { f.busy = 1 },
		"the agent workers could not be read": func(f *fake) { f.busyError = errLeaky },
	} {
		f := newRestartFake(t)
		breakIt(f)
		ctx, cancel := context.WithCancel(context.Background())
		f.onBusy = func(*fake) { cancel() }
		code, out := operate(t, f, func(o operation) error { return o.restart(ctx, target) })
		if code != 1 || len(f.calls) != 0 || !strings.Contains(out, want+"; nothing changed") {
			t.Errorf("exit %d, calls %v, output:\n%s", code, f.calls, out)
		}
		cancel()
	}
}

func TestCountBusyNeverTakesMissingNumbersForAGap(t *testing.T) {
	worker := func(name, phase string) unstructured.Unstructured {
		return object("a", name, map[string]any{"status": map[string]any{"phase": phase}})
	}
	uses := func(name, memory string) unstructured.Unstructured {
		return object("a", name, map[string]any{"containers": []any{map[string]any{"usage": map[string]any{"memory": memory}}}})
	}
	list := func(items ...unstructured.Unstructured) []unstructured.Unstructured { return items }
	for name, tc := range map[string]struct {
		pods, usage []unstructured.Unstructured
		busy        int
		fails       bool
	}{
		"idle":         {list(worker("1", "Running"), worker("2", "Running")), list(uses("1", "13264Ki"), uses("2", "127Mi")), 0, false},
		"one run":      {list(worker("1", "Running"), worker("2", "Running")), list(uses("1", "13264Ki"), uses("2", "390Mi")), 1, false},
		"not measured": {list(worker("1", "Running"), worker("2", "Pending")), list(uses("1", "12Mi")), 1, false},
		"ended pod":    {list(worker("1", "Running"), worker("2", "Failed")), list(uses("1", "12Mi")), 0, false},
		"no container": {list(worker("1", "Running")), list(object("a", "1", map[string]any{})), 1, false},
		"unreadable":   {list(worker("1", "Running")), list(uses("1", "much")), 0, true},
		"no worker":    {nil, nil, 0, true},
		"only ended":   {list(worker("1", "Failed")), nil, 0, true},
	} {
		if busy, err := countBusy(tc.pods, tc.usage); busy != tc.busy || (err != nil) != tc.fails {
			t.Errorf("%s: %d busy, %v", name, busy, err)
		}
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
	for name, worker := range openable {
		if restartable[restartPrefix+strings.TrimPrefix(name, openPrefix)] != worker {
			t.Errorf("%s opens %s", name, worker)
		}
	}
	if len(restartable) != 3 || len(openable) != 3 {
		t.Errorf("got %v and %v", restartable, openable)
	}
}

func TestLostIgnoresWhatWasAlreadyDown(t *testing.T) {
	before := health{deployments: []deployment{{"a/up", 2, 2}, {"a/down", 1, 0}, {"a/half", 2, 1}}}
	for name, tc := range map[string]struct {
		now  []deployment
		want string
	}{
		"same":        {before.deployments, ""},
		"better":      {[]deployment{{"a/up", 2, 2}, {"a/down", 1, 1}, {"a/half", 2, 2}}, ""},
		"scaled down": {[]deployment{{"a/up", 1, 1}, {"a/half", 2, 1}}, ""},
		"fewer":       {[]deployment{{"a/up", 2, 1}}, "a/up"},
		"half gone":   {[]deployment{{"a/up", 2, 2}, {"a/half", 2, 0}}, "a/half"},
	} {
		got := health{deployments: tc.now}.lost(before)
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

func TestImmovablePodFollowsTheBudgets(t *testing.T) {
	budget := func(allowed, healthy, desired int64) unstructured.Unstructured {
		return object("a", "budget", map[string]any{
			"spec":   map[string]any{"selector": map[string]any{"matchLabels": map[string]any{databaseLabel: "db"}}},
			"status": map[string]any{"disruptionsAllowed": allowed, "currentHealthy": healthy, "desiredHealthy": desired, "expectedPods": healthy},
		})
	}
	cluster := func(instances int64) []unstructured.Unstructured {
		return []unstructured.Unstructured{object("a", "db", map[string]any{"spec": map[string]any{"instances": instances}})}
	}
	labeled := func(key, value string) unstructured.Unstructured {
		pod := member("db-1", target, "True")
		pod.SetLabels(map[string]string{databaseLabel: "db", key: value})
		return pod
	}
	primary := labeled("cnpg.io/instanceRole", "primary")
	daemon := member("db-1", target, "True")
	daemon.SetOwnerReferences([]metav1.OwnerReference{{Kind: "DaemonSet"}})
	pending := member("db-1", target, "False")
	pending.Object["status"].(map[string]any)["phase"] = "Pending"
	foreign := member("db-1", target, "True")
	foreign.SetNamespace("b")
	for name, tc := range map[string]struct {
		pod     unstructured.Unstructured
		budget  unstructured.Unstructured
		members int64
		stuck   bool
	}{
		"only member":               {primary, budget(0, 1, 1), 1, true},
		"main copy with another":    {primary, budget(0, 1, 1), 2, false},
		"ordinary pod":              {member("db-1", target, "True"), budget(0, 1, 1), 1, true},
		"eviction allowed":          {member("db-1", target, "True"), budget(1, 2, 1), 1, false},
		"not ready, others healthy": {member("db-1", target, "False"), budget(0, 1, 1), 1, false},
		"not ready, too few":        {member("db-1", target, "False"), budget(0, 0, 1), 1, true},
		"not started":               {pending, budget(0, 0, 1), 1, false},
		"another server":            {member("db-1", "n1", "True"), budget(0, 1, 1), 1, false},
		"another namespace":         {foreign, budget(0, 1, 1), 1, false},
		"DaemonSet":                 {daemon, budget(0, 1, 1), 1, false},
		"instance manager":          {labeled("longhorn.io/component", "instance-manager"), budget(0, 1, 1), 1, false},
	} {
		got, err := immovablePod(target, []unstructured.Unstructured{tc.pod}, []unstructured.Unstructured{tc.budget}, cluster(tc.members))
		if err != nil || (got != "") != tc.stuck {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

func TestReopenOnlyOpens(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fake)
		code   int
		opens  bool
		says   string
	}{
		"closed and healthy":  {func(*fake) {}, 0, true, "Deployments were not compared"},
		"closed, not healthy": {func(f *fake) { f.now.databases[0].ready = 2 }, 0, true, "database a/db is not healthy"},
		"already open":        {func(f *fake) { f.nodes[2].closed = false }, 0, false, "is open"},
		"not ready":           {func(f *fake) { f.nodes[2].ready = false }, 1, false, "nothing changed"},
		"control plane":       {func(f *fake) { f.nodes[2].controlPlane = true }, 1, false, "nothing changed"},
		"missing":             {func(f *fake) { f.nodes = f.nodes[:2] }, 1, false, "nothing changed"},
		"refused":             {func(f *fake) { f.openError = errLeaky }, 3, true, "still closed"},
		"closed again":        {func(f *fake) { f.closedAgain = true }, 3, true, "still closed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestartFake(t)
			f.nodes[2].closed = true
			tc.change(f)
			var want []string
			if tc.opens {
				want = []string{"open " + target}
			}
			code, out := operate(t, f, func(o operation) error { return o.reopen(context.Background(), target) })
			if code != tc.code || !slices.Equal(f.calls, want) || !strings.Contains(out, tc.says) {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}
