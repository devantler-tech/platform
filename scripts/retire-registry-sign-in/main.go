// Command retire-registry-sign-in finds a retired registry sign-in in the Talos
// configuration of the servers, removes it from one worker and restarts that
// worker. KSail carries it over from the running configuration on every update, so
// no deploy removes it.
//
// A removal changes the worker only when Talos accepts the change without a restart. The
// worker keeps presenting the sign-in until it is restarted, which is an operation
// of its own. It never prints a value, a length or a library's error text,
// because those can quote the configuration.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
)

const (
	workflow     = "devantler-tech/platform/.github/workflows/retire-registry-sign-in.yaml@refs/heads/main"
	removePrefix = "remove-registry-sign-in-"
)

// removable maps each reviewed removal to its one server.
var removable = map[string]string{
	removePrefix + "worker-1": "prod-worker-1",
	removePrefix + "worker-2": "prod-worker-2",
	removePrefix + "worker-3": "prod-worker-3",
}

// errAfterWrite has its own exit code, because the output is encrypted and the
// public log shows only the code. In a removal, exit 1 means that nothing
// changed; treat every other failure, also a cancelled run, like this one.
var errAfterWrite = errors.New("the server may have changed; run check-registry-sign-in before anything else")

type server struct {
	name, address, hardware string
	ready, controlPlane     bool
	closed                  bool   // takes no new pods
	boot                    string // the start Kubernetes knows of
}

// settings are a server's running configuration, the copy it starts from, and the
// ID of its current start.
type settings struct {
	running, saved []byte
	boot           string
}

// cluster is the production API surface, replaced in tests.
type cluster interface {
	servers(context.Context) ([]server, error)
	// config returns the running or the saved copy, by its Talos ID.
	config(ctx context.Context, s server, id string) (config.Provider, error)
	// read returns the settings after proving that the address answers for the
	// hardware Kubernetes names.
	read(context.Context, server) (settings, error)
	// apply sends the configuration in the mode that refuses a change needing a
	// restart. A dry run changes nothing.
	apply(ctx context.Context, s server, config []byte, dryRun bool) error

	// These serve the restart.
	health(context.Context) (health, error)
	// busyWorkers counts the agent workers that hold a run now.
	busyWorkers(context.Context) (int, error)
	attached(ctx context.Context, name string) (int, error)
	// immovable names a pod on the server that no eviction could move now.
	immovable(ctx context.Context, name string) (string, error)
	drain(ctx context.Context, name string) error
	open(ctx context.Context, name string) error
	restart(context.Context, server) error
}

type operation struct {
	cluster cluster
	out     io.Writer
	poll    time.Duration
}

func main() {
	os.Exit(exitCode(guarded(run), os.Stderr))
}

// guarded turns a panic into a fixed error: a panic message can hold data. The
// phase is unknown then, so it counts as a possible change.
func guarded(f func() error) (err error) {
	defer func() {
		if recover() != nil {
			err = errAfterWrite
		}
	}()
	return f()
}

func exitCode(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintln(stderr, err)
	for _, look := range []error{errAfterWrite, errUnknown, errStaysClosed, errNotBack, errNotHealthy} {
		if errors.Is(err, look) {
			return 3
		}
	}
	return 1
}

func run() error {
	name := os.Getenv("PROD_OPERATION")
	target, known := removable[name]
	worker, restart := restartable[name]
	closed, reopen := openable[name]
	if len(os.Args) != 1 || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		!known && !restart && !reopen && name != checkOperation || os.Getenv("PROD_OPERATION_CONFIRM") != name {
		return errors.New("retiring a registry sign-in requires its protected first-attempt dispatch")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	production, err := connect(ctx, os.Getenv("KUBECONFIG"), os.Getenv("TALOSCONFIG"))
	if err != nil {
		return err
	}
	defer production.close()
	o := operation{cluster: production, out: os.Stdout, poll: 5 * time.Second}
	if name == checkOperation {
		return o.check(ctx)
	}
	if restart {
		return o.restart(ctx, worker)
	}
	if reopen {
		return o.reopen(ctx, closed)
	}
	return o.remove(ctx, target)
}

func (o operation) remove(ctx context.Context, name string) error {
	target, err := o.find(ctx, name)
	if err != nil {
		return err
	}
	if !target.ready || target.controlPlane {
		return errors.New("the server is not a ready worker; nothing changed")
	}
	before, err := o.cluster.read(ctx, target)
	if err != nil {
		return errors.New("the server could not be read; nothing changed")
	}
	found, err := inspectText(before.running)
	if err != nil {
		return errors.New("the server's settings could not be read; nothing changed")
	}
	if !sameSettings(before.running, before.saved) {
		return errors.New("the server has a pending change; nothing changed")
	}
	if !found.machine {
		o.print("%s old-block=no; nothing to remove", name)
		return nil
	}
	after, path, err := withoutSignIn(before.running)
	if err != nil {
		return fmt.Errorf("%w; nothing changed", err)
	}
	o.print("%s removes only: %s", name, path)
	if o.cluster.apply(ctx, target, after, true) != nil {
		return errors.New("the server did not accept the change without a restart, or did not answer; nothing changed")
	}
	o.print("%s accepts the change without a restart", name)

	// The settings and the server must still be the ones the change was made for.
	again, err := o.cluster.read(ctx, target)
	if err != nil || string(again.running) != string(before.running) || string(again.saved) != string(before.saved) ||
		again.boot != before.boot {
		return errors.New("the server's settings changed meanwhile; nothing changed")
	}
	if current, err := o.find(ctx, name); err != nil || current != target {
		return errors.New("the server changed meanwhile; nothing changed")
	}

	if o.cluster.apply(ctx, target, after, false) != nil {
		return errAfterWrite
	}
	return o.verify(ctx, target, after, before.boot)
}

// verify waits until the running and the saved settings equal what was sent,
// and requires that the server did not restart.
func (o operation) verify(ctx context.Context, target server, want []byte, boot string) error {
	for range 12 {
		current, err := o.cluster.read(ctx, target)
		if err == nil && sameSettings(current.running, want) && sameSettings(current.saved, want) {
			found, err := inspectText(current.running)
			now, findErr := o.find(ctx, target.name)
			if err != nil || found.machine || current.boot != boot || findErr != nil || now != target {
				return errAfterWrite
			}
			o.print("%s old-block=no document=%s restarted=no", target.name, yesNo(found.document))
			return nil
		}
		select {
		case <-ctx.Done():
			return errAfterWrite
		case <-time.After(o.poll):
		}
	}
	return errAfterWrite
}

func (o operation) find(ctx context.Context, name string) (server, error) {
	servers, err := o.cluster.servers(ctx)
	if err == nil {
		for _, s := range servers {
			if s.name == name {
				return s, nil
			}
		}
	}
	return server{}, errors.New("the server could not be found; nothing changed")
}

func (o operation) print(format string, values ...any) {
	_, _ = fmt.Fprintln(o.out, strings.TrimSpace(fmt.Sprintf(format, values...)))
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
