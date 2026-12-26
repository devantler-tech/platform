package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func check(o operation) error { return o.check(context.Background()) }

// notFound is the error the Talos resource API returns for a missing resource.
type notFound struct{ error }

func (notFound) NotFoundError() {}

func TestInspectFindsEachFormOfASignIn(t *testing.T) {
	const bare = "version: v1alpha1\nmachine:\n  type: worker\n"
	file := func(path, content string) string {
		return bare + "  files:\n    - path: " + path + "\n      op: create\n      content: " + content + "\n"
	}
	for name, tc := range map[string]struct {
		raw  string
		want finding
	}{
		"none":                       {bare, finding{}},
		"old block":                  {bare + signIn, finding{machine: true}},
		"document":                   {bare + authDocument, finding{document: true}},
		"certificate settings alone": {bare + "  registries:\n    config:\n      ghcr.io:\n        tls:\n          insecureSkipVerify: true\n", finding{}},
		"document of another":        {bare + strings.Replace(authDocument, "ghcr.io", "registry.example", 1), finding{other: true}},
		"old block of another":       {bare + strings.Replace(signIn, "ghcr.io", "registry.example", 1), finding{other: true}},
		"file for containerd":        {file("/etc/cri/conf.d/20-customization.part", syntheticSecret), finding{other: true}},
		"file naming the registry":   {file("/var/other", "ghcr.io "+syntheticSecret), finding{other: true}},
		"unrelated file":             {file("/var/other", "harmless"), finding{}},
	} {
		t.Run(name, func(t *testing.T) {
			provider, err := configloader.NewFromBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if got := inspect(provider); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCheckReadsEveryServerAndChangesNone(t *testing.T) {
	const active, persistent = " " + configresource.ActiveID, " " + configresource.PersistentID
	missing, refused := notFound{errLeaky}, grpcstatus.Error(codes.Unavailable, syntheticSecret)
	complete := []string{
		"prod-control-plane-1 active     machine=no document=no mirror=no other=no",
		"prod-control-plane-1 persistent machine=no document=no mirror=no other=no",
		"prod-worker-1 active     machine=yes document=yes mirror=no other=no",
		"prod-worker-1 persistent machine=yes document=yes mirror=no other=no",
		"prod-worker-3 active     machine=yes document=no mirror=no other=no",
		"prod-worker-3 persistent machine=yes document=no mirror=no other=no",
	}
	with := func(line int, text string) []string {
		lines := slices.Clone(complete)
		lines[line] = text
		return lines
	}
	for name, tc := range map[string]struct {
		errors map[string]error
		want   []string
		code   int
	}{
		"all read":           {nil, complete, 0},
		"no saved copy":      {map[string]error{target + persistent: missing}, complete, 0},
		"no active copy":     {map[string]error{target + active: missing}, with(4, "prod-worker-3 active     unknown Unknown"), 3},
		"saved copy refused": {map[string]error{target + persistent: refused}, with(5, "prod-worker-3 persistent unknown Unavailable"), 3},
		"neither copy": {map[string]error{target + active: missing, target + persistent: missing},
			append(slices.Clone(complete[:4]), "prod-worker-3 active     unknown Unknown", "prod-worker-3 persistent unknown Unknown"), 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.configErrors = tc.errors
			code, out := operate(t, f, check)
			var got []string
			padding := map[int]bool{}
			for line := range strings.Lines(strings.TrimSuffix(out, errUnknown.Error()+"\n")) {
				line = strings.TrimSuffix(line, "\n")
				padding[len(line)-len(strings.Fields(line)[0])] = true
				got = append(got, strings.TrimRight(line, " "))
			}
			if code != tc.code || !slices.Equal(got, tc.want) || len(f.calls) != 0 {
				t.Errorf("exit %d, calls %v, output:\n%s", code, f.calls, out)
			}
			// The public log shows the length of the encrypted output.
			if len(padding) != 1 {
				t.Error("the width of a line depends on what was found")
			}
		})
	}
}

func TestCheckNeverPassesWithoutServers(t *testing.T) {
	for name, breakIt := range map[string]func(*fake){
		"no servers": func(f *fake) { f.nodes = nil },
		"list fails": func(f *fake) { f.listError = errLeaky },
		"panic":      func(f *fake) { f.panicOnRead = true },
	} {
		f := newFake(t)
		breakIt(f)
		if code, out := operate(t, f, check); code != 3 {
			t.Errorf("%s: exit %d, output:\n%s", name, code, out)
		}
	}
}

func TestReadConfigProvesTheHardwareFirst(t *testing.T) {
	ctx := context.Background()
	resources := state.WrapCore(inmem.NewState())
	provider, err := configloader.NewFromBytes(workerConfig(t, signIn))
	if err != nil {
		t.Fatal(err)
	}
	if err := resources.Create(ctx, configresource.NewMachineConfigWithID(provider, configresource.ActiveID)); err != nil {
		t.Fatal(err)
	}
	// Without its hardware the answer must not look like a missing saved copy.
	if _, err := readConfig(ctx, resources, "abc", configresource.PersistentID); !errors.Is(err, errServer) || state.IsNotFoundError(err) {
		t.Fatalf("no hardware: %v", err)
	}
	host := hardware.NewSystemInformation(hardware.SystemInformationID)
	host.TypedSpec().UUID = "ABC"
	if err := resources.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(ctx, resources, "other", configresource.ActiveID); !errors.Is(err, errServer) {
		t.Fatalf("another machine answered: %v", err)
	}
	if got, err := readConfig(ctx, resources, "abc", configresource.ActiveID); err != nil || !inspect(got).machine {
		t.Fatalf("running copy: %v", err)
	}
	if _, err := readConfig(ctx, resources, "abc", configresource.PersistentID); !state.IsNotFoundError(err) {
		t.Fatalf("missing saved copy: %v", err)
	}
	for _, s := range []server{{name: "n", hardware: "abc"}, {name: "n", address: "10.0.0.3"}} {
		if _, err := (&production{}).config(ctx, s, configresource.ActiveID); !errors.Is(err, errServer) {
			t.Errorf("a server without an address or hardware was read: %v", err)
		}
	}
}

func TestRunAcceptsTheCheck(t *testing.T) {
	for key, value := range map[string]string{
		"GITHUB_WORKFLOW_REF": workflow, "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_RUN_ATTEMPT": "1",
		"PROD_OPERATION": checkOperation, "PROD_OPERATION_CONFIRM": checkOperation, "KUBECONFIG": "", "TALOSCONFIG": "",
	} {
		t.Setenv(key, value)
	}
	old := setArgs([]string{"program"})
	defer setArgs(old)
	if err := run(); err == nil || strings.Contains(err.Error(), "dispatch") {
		t.Fatalf("got %v", err)
	}
	t.Setenv("PROD_OPERATION_CONFIRM", removePrefix+"worker-3")
	if err := run(); err == nil || !strings.Contains(err.Error(), "dispatch") {
		t.Fatalf("a confirmation for another operation was accepted: %v", err)
	}
}

func TestCheckNeverReportsSettingsWithoutAMachine(t *testing.T) {
	f := newFake(t)
	only := []byte(strings.TrimPrefix(authDocument, "---\n"))
	f.settings[target] = settings{only, only, "1"}
	code, out := operate(t, f, check)
	if code != 3 || strings.Count(out, target+" active     unknown") != 1 || strings.Contains(out, target+" active     machine=") {
		t.Fatalf("exit %d, output:\n%s", code, out)
	}
}
