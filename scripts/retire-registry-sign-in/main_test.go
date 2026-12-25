package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
)

var errLeaky = errors.New("library text quoting " + syntheticUser + " and " + syntheticSecret)

// fake is a cluster whose errors quote the credential, as a library's could.
type fake struct {
	nodes    []server
	settings map[string]settings
	calls    []string

	listError, dryRunError, applyError error
	afterDryRun, afterApply            func(*fake)
	ignoreApply, panicOnRead           bool
}

func (f *fake) servers(context.Context) ([]server, error) {
	return slices.Clone(f.nodes), f.listError
}

func (f *fake) read(_ context.Context, s server) (settings, error) {
	if f.panicOnRead {
		panic(syntheticSecret)
	}
	current, ok := f.settings[s.name]
	if !ok {
		return settings{}, errLeaky
	}
	return current, nil
}

func (f *fake) apply(_ context.Context, s server, raw []byte, dryRun bool) error {
	if dryRun {
		f.calls = append(f.calls, "dry-run "+s.name)
		if f.afterDryRun != nil {
			f.afterDryRun(f)
		}
		return f.dryRunError
	}
	f.calls = append(f.calls, "apply "+s.name)
	if !f.ignoreApply {
		f.settings[s.name] = settings{raw, raw}
	}
	if f.afterApply != nil {
		f.afterApply(f)
	}
	return f.applyError
}

const target = "prod-worker-3"

func newFake(t *testing.T) *fake {
	both := workerConfig(t, signIn, authDocument)
	old := workerConfig(t, signIn, otherDocument)
	clean := workerConfig(t, "", otherDocument)
	return &fake{
		nodes: []server{
			{name: "prod-control-plane-1", address: "10.0.0.1", hardware: "a", boot: "1", ready: true, controlPlane: true},
			{name: "prod-worker-1", address: "10.0.0.2", hardware: "b", boot: "1", ready: true},
			{name: target, address: "10.0.0.3", hardware: "c", boot: "1", ready: true},
		},
		settings: map[string]settings{
			"prod-control-plane-1": {clean, clean}, "prod-worker-1": {both, both}, target: {old, old},
		},
	}
}

// allowed lists every line the program may print. A value, a hash or a length
// of the credential matches none of them.
var allowed = regexp.MustCompile(`^(` + strings.Join([]string{
	`prod-(control-plane|worker)-[1-3] old-block=(yes|no|unknown) document=(yes|no|unknown)`,
	`servers=[0-9]`,
	`prod-worker-3 old-block=no; nothing to remove`,
	`prod-worker-3 removes only: machine\.registries`,
	`prod-worker-3 accepts the change without a restart`,
	`prod-worker-3 old-block=no document=(yes|no) restarted=no`,
	`[a-zA-Z' ;-]+`,
}, "|") + `)$`)

// operate runs f the way main does and returns everything it prints.
func operate(t *testing.T, f *fake, action func(operation) error) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := exitCode(guarded(func() error {
		return action(operation{cluster: f, out: &out, poll: time.Microsecond})
	}), &out)
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if !allowed.MatchString(line) || strings.Contains(line, "synthetic") {
			t.Fatalf("a line outside the reviewed output was printed: %q", line)
		}
	}
	return code, out.String()
}

func check(o operation) error  { return o.check(context.Background()) }
func remove(o operation) error { return o.remove(context.Background(), target) }

func TestCheckReportsEveryServerAndFailsOnUnknown(t *testing.T) {
	f := newFake(t)
	code, out := operate(t, f, check)
	want := "prod-control-plane-1 old-block=no document=no\nprod-worker-1 old-block=yes document=yes\n" +
		target + " old-block=yes document=no\nservers=3\n"
	if code != 0 || out != want || len(f.calls) != 0 {
		t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
	}

	// The saved copy counts as well: a server starts from it.
	f = newFake(t)
	f.settings[target] = settings{running: f.settings["prod-control-plane-1"].running, saved: f.settings[target].saved}
	if _, out = operate(t, f, check); !strings.Contains(out, target+" old-block=yes document=no\n") {
		t.Fatalf("a sign-in only in the saved copy was missed:\n%s", out)
	}

	for name, breakIt := range map[string]func(*fake){
		"unreadable server": func(f *fake) { delete(f.settings, "prod-worker-1") },
		"broken settings":   func(f *fake) { f.settings["prod-worker-1"] = settings{[]byte("x: [" + syntheticSecret), nil} },
	} {
		f = newFake(t)
		breakIt(f)
		code, out = operate(t, f, check)
		if code != 1 || !strings.Contains(out, "prod-worker-1 old-block=unknown document=unknown\n") ||
			!strings.Contains(out, target+" old-block=yes document=no\n") {
			t.Fatalf("%s: exit %d, output:\n%s", name, code, out)
		}
	}
	for name, breakIt := range map[string]func(*fake){
		"list fails": func(f *fake) { f.listError = errLeaky },
		"no servers": func(f *fake) { f.nodes = nil },
	} {
		f = newFake(t)
		breakIt(f)
		if code, out = operate(t, f, check); code != 1 || strings.Contains(out, "old-block") {
			t.Fatalf("%s: exit %d, output:\n%s", name, code, out)
		}
	}
}

func TestRemoveChangesOneServerOnce(t *testing.T) {
	f := newFake(t)
	other := f.settings["prod-worker-1"]
	code, out := operate(t, f, remove)
	if code != 0 || !slices.Equal(f.calls, []string{"dry-run " + target, "apply " + target}) ||
		!strings.HasSuffix(out, target+" old-block=no document=no restarted=no\n") {
		t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
	}
	if !bytes.Equal(f.settings["prod-worker-1"].running, other.running) {
		t.Fatal("another server changed")
	}
	f.calls = nil
	if code, out = operate(t, f, remove); code != 0 || len(f.calls) != 0 || out != target+" old-block=no; nothing to remove\n" {
		t.Fatalf("second run: exit %d, calls %v, output:\n%s", code, f.calls, out)
	}
}

func TestRemoveStopsBeforeTheChange(t *testing.T) {
	node := func(change func(*server)) func(*fake) {
		return func(f *fake) { change(&f.nodes[2]) }
	}
	for name, breakIt := range map[string]func(*fake){
		"server missing": func(f *fake) { f.nodes = f.nodes[:2] },
		"list fails":     func(f *fake) { f.listError = errLeaky },
		"not ready":      node(func(s *server) { s.ready = false }),
		"control plane":  node(func(s *server) { s.controlPlane = true }),
		"unreadable":     func(f *fake) { delete(f.settings, target) },
		"pending change": func(f *fake) {
			f.settings[target] = settings{f.settings[target].running, f.settings["prod-worker-1"].saved}
		},
		"needs a restart":    func(f *fake) { f.dryRunError = errLeaky },
		"settings move":      func(f *fake) { f.afterDryRun = func(f *fake) { f.settings[target] = f.settings["prod-worker-1"] } },
		"server restarts":    func(f *fake) { f.afterDryRun = func(f *fake) { f.nodes[2].boot = "2" } },
		"unreadable after":   func(f *fake) { f.afterDryRun = func(f *fake) { delete(f.settings, target) } },
		"hardware exchanged": func(f *fake) { f.afterDryRun = func(f *fake) { f.nodes[2].hardware = "d" } },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			breakIt(f)
			code, out := operate(t, f, remove)
			if code != 1 || slices.Contains(f.calls, "apply "+target) || !strings.Contains(out, "nothing changed") {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}

func TestRemoveReportsAnUncertainChange(t *testing.T) {
	for name, breakIt := range map[string]func(*fake){
		"apply fails":        func(f *fake) { f.applyError = errLeaky },
		"change not visible": func(f *fake) { f.ignoreApply = true },
		"only running changed": func(f *fake) {
			before := f.settings[target].saved
			f.afterApply = func(f *fake) { f.settings[target] = settings{f.settings[target].running, before} }
		},
		"server restarted": func(f *fake) { f.afterApply = func(f *fake) { f.nodes[2].boot = "2" } },
		"server unready":   func(f *fake) { f.afterApply = func(f *fake) { f.nodes[2].ready = false } },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			breakIt(f)
			if code, out := operate(t, f, remove); code != 3 || strings.Count(strings.Join(f.calls, "\n"), "apply") != 1 {
				t.Fatalf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
		})
	}
}

func TestPanicPrintsNoValue(t *testing.T) {
	f := newFake(t)
	f.panicOnRead = true
	if code, out := operate(t, f, check); code != 3 || out != errAfterWrite.Error()+"\n" {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func TestRunRequiresItsDispatch(t *testing.T) {
	good := map[string]string{
		"GITHUB_WORKFLOW_REF": workflow, "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_RUN_ATTEMPT": "1",
		"PROD_OPERATION": checkName, "PROD_OPERATION_CONFIRM": checkName, "KUBECONFIG": "", "TALOSCONFIG": "",
	}
	for key, value := range map[string]string{
		"GITHUB_WORKFLOW_REF": "other", "GITHUB_EVENT_NAME": "push", "GITHUB_RUN_ATTEMPT": "2",
		"PROD_OPERATION": removePrefix + "control-plane-1", "PROD_OPERATION_CONFIRM": "yes", "": "",
	} {
		t.Run(key, func(t *testing.T) {
			for k, v := range good {
				t.Setenv(k, v)
			}
			if key != "" {
				t.Setenv(key, value)
			}
			// The test binary has arguments of its own, which run refuses.
			old := setArgs([]string{"program"})
			defer setArgs(old)
			err := run()
			if err == nil || strings.Contains(err.Error(), "dispatch") != (key != "") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestFromNode(t *testing.T) {
	node := corev1.Node{}
	node.Name, node.Labels = "n", map[string]string{"node-role.kubernetes.io/control-plane": ""}
	node.Status.NodeInfo = corev1.NodeSystemInfo{SystemUUID: "u", BootID: "b"}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: "192.0.2.1"}, {Type: corev1.NodeInternalIP, Address: "10.0.0.9"}}
	if got := fromNode(node); got != (server{name: "n", address: "10.0.0.9", hardware: "u", boot: "b", ready: true, controlPlane: true}) {
		t.Fatalf("got %+v", got)
	}
}

func TestReadSettingsUsesTheResourcesTalosServes(t *testing.T) {
	ctx := context.Background()
	raw, other := workerConfig(t, signIn), workerConfig(t, "")
	resources := state.WrapCore(inmem.NewState())
	host := hardware.NewSystemInformation(hardware.SystemInformationID)
	host.TypedSpec().UUID = "ABC"
	create := func(id resource.ID, raw []byte) {
		t.Helper()
		provider, err := configloader.NewFromBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := resources.Create(ctx, config.NewMachineConfigWithID(provider, id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := resources.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	if _, err := readSettings(ctx, resources, "abc"); err != errServer {
		t.Fatalf("missing settings: %v", err)
	}
	create(config.ActiveID, raw)
	got, err := readSettings(ctx, resources, "abc")
	if err != nil || !bytes.Equal(got.running, raw) || !bytes.Equal(got.saved, raw) {
		t.Fatalf("without a saved copy: %v", err)
	}
	create(config.PersistentID, other)
	got, err = readSettings(ctx, resources, "abc")
	if err != nil || !bytes.Equal(got.running, raw) || !bytes.Equal(got.saved, other) {
		t.Fatalf("with a saved copy: %v", err)
	}
	if _, err = readSettings(ctx, resources, "other"); err != errServer {
		t.Fatalf("another machine answered: %v", err)
	}
}

type fakeMachine struct {
	machine.MachineServiceClient
	request  *machine.ApplyConfigurationRequest
	response *machine.ApplyConfigurationResponse
	err      error
}

func (f *fakeMachine) ApplyConfiguration(_ context.Context, request *machine.ApplyConfigurationRequest, _ ...grpc.CallOption) (*machine.ApplyConfigurationResponse, error) {
	f.request = request
	return f.response, f.err
}

func TestApplyNeverAllowsARestart(t *testing.T) {
	answer := func(modes ...machine.ApplyConfigurationRequest_Mode) *machine.ApplyConfigurationResponse {
		response := &machine.ApplyConfigurationResponse{}
		for _, mode := range modes {
			response.Messages = append(response.Messages, &machine.ApplyConfiguration{Mode: mode, ModeDetails: syntheticSecret})
		}
		return response
	}
	const noReboot = machine.ApplyConfigurationRequest_NO_REBOOT
	for name, tc := range map[string]struct {
		api *fakeMachine
		ok  bool
	}{
		"accepted":     {&fakeMachine{response: answer(noReboot)}, true},
		"refused":      {&fakeMachine{err: errLeaky}, false},
		"would reboot": {&fakeMachine{response: answer(machine.ApplyConfigurationRequest_REBOOT)}, false},
		"no answer":    {&fakeMachine{response: answer()}, false},
		"two answers":  {&fakeMachine{response: answer(noReboot, noReboot)}, false},
	} {
		for _, dryRun := range []bool{true, false} {
			p := &production{talos: &talos.Client{MachineClient: tc.api}}
			err := p.apply(context.Background(), server{address: "10.0.0.3"}, []byte("x"), dryRun)
			if (err == nil) != tc.ok || err != nil && err != errServer {
				t.Errorf("%s: %v", name, err)
			}
			if r := tc.api.request; r.Mode != noReboot || r.DryRun != dryRun || string(r.Data) != "x" {
				t.Errorf("%s: wrong request", name)
			}
		}
	}
}

func setArgs(args []string) []string {
	old := os.Args
	os.Args = args
	return old
}
