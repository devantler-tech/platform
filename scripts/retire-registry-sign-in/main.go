// Command retire-registry-sign-in finds and removes a retired registry sign-in
// that KSail carries over from a server's running Talos configuration on every
// update, so no deploy can remove it.
//
// The check changes nothing. For each server it prints only yes or no. The
// removal changes one worker, and only when Talos accepts the change without a
// restart. Neither prints a value, a length or a library's error text, because
// those can quote the configuration.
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
)

const (
	workflow     = "devantler-tech/platform/.github/workflows/retire-registry-sign-in.yaml@refs/heads/main"
	checkName    = "check-registry-sign-in"
	removePrefix = "remove-registry-sign-in-"
)

// removable maps each reviewed removal to its one server.
var removable = map[string]string{
	removePrefix + "worker-1": "prod-worker-1",
	removePrefix + "worker-2": "prod-worker-2",
	removePrefix + "worker-3": "prod-worker-3",
}

// errAfterWrite has its own exit code, because the output is encrypted and the
// public log shows only the code. A cancelled run ends with the runner's code:
// treat that like this one.
var errAfterWrite = errors.New("the server may have changed; run the check before anything else")

type server struct {
	name, address, hardware, boot string
	ready, controlPlane           bool
}

// settings are a server's running configuration and the copy it starts from.
type settings struct{ running, saved []byte }

func (s settings) inspect() (findings, error) {
	running, err := inspect(s.running)
	if err != nil {
		return findings{}, err
	}
	saved, err := inspect(s.saved)
	return running.or(saved), err
}

// cluster is the production API surface, replaced in tests.
type cluster interface {
	servers(context.Context) ([]server, error)
	// read returns the settings after proving that the address answers for the
	// hardware Kubernetes names.
	read(context.Context, server) (settings, error)
	// apply sends the configuration in the mode that refuses a change needing a
	// restart. A dry run changes nothing.
	apply(ctx context.Context, s server, config []byte, dryRun bool) error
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
	fmt.Fprintln(stderr, err)
	if errors.Is(err, errAfterWrite) {
		return 3
	}
	return 1
}

func run() error {
	name := os.Getenv("PROD_OPERATION")
	target, remove := removable[name]
	if len(os.Args) != 1 || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		(name != checkName && !remove) || os.Getenv("PROD_OPERATION_CONFIRM") != name {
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
	if remove {
		return o.remove(ctx, target)
	}
	return o.check(ctx)
}

// check reports every server. One that cannot be read is unknown, and the run
// fails after the others were reported.
func (o operation) check(ctx context.Context) error {
	servers, err := o.cluster.servers(ctx)
	if err != nil || len(servers) == 0 {
		return errors.New("the servers could not be listed")
	}
	unknown := false
	for _, s := range servers {
		current, err := o.cluster.read(ctx, s)
		var found findings
		if err == nil {
			found, err = current.inspect()
		}
		if err != nil {
			unknown = true
			o.print("%s old-block=unknown document=unknown", s.name)
			continue
		}
		o.print("%s old-block=%s document=%s", s.name, yesNo(found.oldBlock), yesNo(found.document))
	}
	o.print("servers=%d", len(servers))
	if unknown {
		return errors.New("at least one server could not be read")
	}
	return nil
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
	found, err := before.inspect()
	if err != nil {
		return errors.New("the server's settings could not be read; nothing changed")
	}
	if !sameSettings(before.running, before.saved) {
		return errors.New("the server has a pending change; nothing changed")
	}
	if !found.oldBlock {
		o.print("%s old-block=no; nothing to remove", name)
		return nil
	}
	after, path, err := withoutSignIn(before.running)
	if err != nil {
		return fmt.Errorf("%w; nothing changed", err)
	}
	o.print("%s removes only: %s", name, path)
	if o.cluster.apply(ctx, target, after, true) != nil {
		return errors.New("the server refuses this change without a restart; nothing changed")
	}
	o.print("%s accepts the change without a restart", name)

	// The settings and the server must still be the ones the change was made for.
	again, err := o.cluster.read(ctx, target)
	if err != nil || string(again.running) != string(before.running) || string(again.saved) != string(before.saved) {
		return errors.New("the server's settings changed meanwhile; nothing changed")
	}
	if current, err := o.find(ctx, name); err != nil || current != target {
		return errors.New("the server changed meanwhile; nothing changed")
	}

	if o.cluster.apply(ctx, target, after, false) != nil {
		return errAfterWrite
	}
	return o.verify(ctx, target, after)
}

// verify waits until the running and the saved settings equal what was sent,
// and requires that the server did not restart.
func (o operation) verify(ctx context.Context, target server, want []byte) error {
	for range 12 {
		current, err := o.cluster.read(ctx, target)
		if err == nil && sameSettings(current.running, want) && sameSettings(current.saved, want) {
			found, err := current.inspect()
			now, findErr := o.find(ctx, target.name)
			if err != nil || found.oldBlock || findErr != nil || now != target {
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
	fmt.Fprintln(o.out, strings.TrimSpace(fmt.Sprintf(format, values...)))
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
