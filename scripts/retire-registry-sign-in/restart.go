package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	restartPrefix = "restart-"
	openPrefix    = "open-"
)

// restartable maps each reviewed restart to its one server.
var restartable = map[string]string{
	restartPrefix + "worker-1": "prod-worker-1",
	restartPrefix + "worker-2": "prod-worker-2",
	restartPrefix + "worker-3": "prod-worker-3",
	restartPrefix + "worker-4": "prod-worker-4",
	restartPrefix + "worker-5": "prod-worker-5",
	restartPrefix + "worker-6": "prod-worker-6",
}

// openable maps each reviewed opening to its one server.
var openable = map[string]string{
	openPrefix + "worker-1": "prod-worker-1",
	openPrefix + "worker-2": "prod-worker-2",
	openPrefix + "worker-3": "prod-worker-3",
	openPrefix + "worker-4": "prod-worker-4",
	openPrefix + "worker-5": "prod-worker-5",
	openPrefix + "worker-6": "prod-worker-6",
}

// These errors share exit code 3 with errAfterWrite: someone has to look.
var (
	errStaysClosed = errors.New("the server is still closed for new pods; look at it before anything else")
	errNotBack     = errors.New("the server did not come back with a new start; it stays closed, look at it before anything else")
	errNotHealthy  = errors.New("the server restarted and is open, but not everything is healthy; restart no other server")
)

type (
	database struct {
		name             string
		instances, ready int
		healthy          bool // the operator's own verdict
		primaryReady     bool
		primaryNode      string
		sharesServer     bool // two members run on one server
	}
	statefulSet struct {
		name        string
		want, ready int
	}
	deployment struct {
		name            string
		want, available int
	}
	volume struct {
		name, robustness string
		copies           int
	}
)

// health is what a restart must not break. volumes are the attached ones.
type health struct {
	databases    []database
	statefulSets []statefulSet
	deployments  []deployment
	volumes      []volume
	pluginReady  bool // without the backup plugin no database can switch over
}

// complete returns why a restart must not start, or nothing.
func (h health) complete() string {
	if len(h.databases) == 0 || len(h.statefulSets) == 0 || len(h.volumes) == 0 {
		return "the databases, StatefulSets or volumes could not be listed"
	}
	if !h.pluginReady {
		return "the database backup plugin is not ready"
	}
	for _, d := range h.databases {
		if !d.healthy || !d.primaryReady || d.ready != d.instances {
			return "database " + d.name + " is not healthy"
		}
		if d.sharesServer {
			return "database " + d.name + " has two members on one server"
		}
	}
	for _, s := range h.statefulSets {
		if s.ready != s.want {
			return "StatefulSet " + s.name + " is not ready"
		}
	}
	return h.volumesHealthy()
}

// serving returns what keeps the emptied server from being restarted, or
// nothing. Members that wait for this server may be missing, one of each.
func (h health) serving(emptied string) string {
	if len(h.databases) == 0 || len(h.statefulSets) == 0 || len(h.volumes) == 0 {
		return "the databases, StatefulSets or volumes could not be listed"
	}
	if !h.pluginReady {
		return "the database backup plugin is not ready"
	}
	for _, d := range h.databases {
		if !d.primaryReady || d.primaryNode == emptied || d.ready < d.instances-1 {
			return "database " + d.name + " does not serve from another server"
		}
	}
	for _, s := range h.statefulSets {
		if s.ready < s.want-1 {
			return "StatefulSet " + s.name + " lost more than one member"
		}
	}
	return h.volumesHealthy()
}

// lost returns a Deployment with fewer pods than before, or nothing. One that was
// already down does not count, so it cannot block a repair.
func (h health) lost(before health) string {
	now := map[string]deployment{}
	for _, d := range h.deployments {
		now[d.name] = d
	}
	for _, d := range before.deployments {
		if current, exists := now[d.name]; exists && current.available < min(d.available, current.want) {
			return "Deployment " + d.name + " has fewer pods than before"
		}
	}
	return ""
}

// volumesHealthy requires every copy, because one of them can be on the server
// that restarts.
func (h health) volumesHealthy() string {
	for _, v := range h.volumes {
		if v.robustness != "healthy" || v.copies < 2 {
			return "volume " + v.name + " is not healthy or has a single copy"
		}
	}
	return ""
}

// restart empties one repaired worker, restarts it once and opens it again.
func (o operation) restart(ctx context.Context, name string) error {
	target, err := o.find(ctx, name)
	if err != nil {
		return err
	}
	if !target.ready || target.controlPlane || target.closed {
		return errors.New("the server is not a ready and open worker; nothing changed")
	}
	before, err := o.cluster.read(ctx, target)
	if err != nil {
		return errors.New("the server could not be read; nothing changed")
	}
	found, err := inspectText(before.running)
	if err != nil || !sameSettings(before.running, before.saved) {
		return errors.New("the server's settings could not be read or have a pending change; nothing changed")
	}
	if found.machine {
		return errors.New("the server still has the old sign-in, so a restart would not help; nothing changed")
	}
	if reason := o.quiet(ctx); reason != "" {
		return fmt.Errorf("%s; nothing changed", reason)
	}
	if reason := o.notReady(ctx, name, health.complete); reason != "" {
		return fmt.Errorf("%s; nothing changed", reason)
	}
	start, err := o.cluster.health(ctx)
	if err != nil {
		return errors.New("the state of the cluster could not be read; nothing changed")
	}
	if stuck, err := o.cluster.immovable(ctx, name); err != nil || stuck != "" {
		if err != nil {
			return errors.New("the disruption budgets could not be read; nothing changed")
		}
		return fmt.Errorf("pod %s has a budget that allows no eviction; nothing changed", stuck)
	}

	o.print("%s is being emptied", name)
	if err := o.empty(ctx, target, before.boot); err != nil {
		// Also after a cancel: a closed server would keep its pods away.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*requestTimeout)
		defer cancel()
		if !o.opened(cleanup, name) {
			return errStaysClosed
		}
		return fmt.Errorf("%w; the server was not restarted and is open again", err)
	}

	// One request, whatever it answers: only a new start proves the restart.
	o.print("%s is empty and gets one restart", name)
	_ = o.cluster.restart(ctx, target)
	if !o.wait(ctx, 15*time.Minute, func() bool {
		after, err := o.cluster.read(ctx, target)
		if err != nil || after.boot == before.boot {
			return false
		}
		now, err := o.find(ctx, name)
		// Kubernetes shows the old state for a while, so it must name the new start.
		return err == nil && now.sameMachine(target) && now.ready && now.boot == after.boot
	}) {
		return errNotBack
	}
	if !o.opened(ctx, name) {
		return errStaysClosed
	}
	o.print("%s restarted and is open", name)

	after, err := o.cluster.read(ctx, target)
	if err != nil {
		return errNotHealthy
	}
	if found, err := inspectText(after.running); err != nil || found.machine || !sameSettings(after.running, after.saved) {
		return errNotHealthy
	}
	problem := ""
	if !o.wait(ctx, 20*time.Minute, func() bool {
		problem = o.notReady(ctx, "", func(h health) string {
			if reason := h.complete(); reason != "" {
				return reason
			}
			return h.lost(start)
		})
		return problem == ""
	}) {
		return fmt.Errorf("%s: %w", problem, errNotHealthy)
	}
	o.print("%s old-block=no; everything is healthy", name)
	return nil
}

// quietReadings in a row without a run mean that no agent works. At the poll of a
// real run they take three minutes, because a run that starts uses little at first.
const quietReadings = 36

// quiet waits for a gap between agent runs, because the restart moves programs that
// every run depends on. An agent may start this as the last act of its own run, so it
// waits instead of refusing at once. It returns why there was no gap, or nothing.
func (o operation) quiet(ctx context.Context) string {
	reason, quiet := "", 0
	if !o.wait(ctx, 20*time.Minute, func() bool {
		busy, err := o.cluster.busyWorkers(ctx)
		switch {
		case err != nil:
			reason, quiet = "the agent workers could not be read", 0
		case busy > 0:
			reason, quiet = "an agent run is active", 0
		default:
			quiet++
		}
		return quiet >= quietReadings
	}) {
		if reason == "" {
			return "the wait for a gap between agent runs was cancelled"
		}
		return reason
	}
	return ""
}

// reopen opens a worker that a lost restart run left closed. It works the same
// whether the restart was already sent or not, and never restarts anything.
func (o operation) reopen(ctx context.Context, name string) error {
	target, err := o.find(ctx, name)
	if err != nil {
		return err
	}
	if !target.ready || target.controlPlane {
		return errors.New("the server is not a ready worker; nothing changed")
	}
	if target.closed && !o.opened(ctx, name) {
		return errStaysClosed
	}
	problem := o.notReady(ctx, "", health.complete)
	if problem == "" {
		problem = "servers, databases, StatefulSets and volumes are healthy, Deployments were not compared"
	}
	o.print("%s is open; %s", name, problem)
	return nil
}

// opened reads the server again, because a late answer to the drain could have
// closed it once more.
func (o operation) opened(ctx context.Context, name string) bool {
	if o.cluster.open(ctx, name) != nil {
		return false
	}
	now, err := o.find(ctx, name)
	return err == nil && !now.closed
}

// empty moves the pods away and returns once the server may be restarted.
func (o operation) empty(ctx context.Context, target server, boot string) error {
	if o.cluster.drain(ctx, target.name) != nil {
		return errors.New("not every pod could leave the server")
	}
	reason := "the server still has disks"
	if !o.wait(ctx, 10*time.Minute, func() bool {
		if disks, err := o.cluster.attached(ctx, target.name); err != nil || disks != 0 {
			reason = "the server still has disks"
			return false
		}
		reason = o.notReady(ctx, target.name, func(h health) string { return h.serving(target.name) })
		return reason == ""
	}) {
		return errors.New(reason)
	}
	now, err := o.find(ctx, target.name)
	current, readErr := o.cluster.read(ctx, target)
	if err != nil || readErr != nil || !now.sameMachine(target) || !now.ready || !now.closed || current.boot != boot {
		return errors.New("the server changed meanwhile")
	}
	return nil
}

// notReady returns the first problem on any server except the named one, or with
// what runs on them.
func (o operation) notReady(ctx context.Context, except string, judge func(health) string) string {
	servers, err := o.cluster.servers(ctx)
	if err != nil || len(servers) == 0 {
		return "the servers could not be listed"
	}
	for _, s := range servers {
		if s.name != except && (!s.ready || s.closed) {
			return "server " + s.name + " is not ready and open"
		}
	}
	current, err := o.cluster.health(ctx)
	if err != nil {
		return "the state of the cluster could not be read"
	}
	return judge(current)
}

func (o operation) wait(ctx context.Context, limit time.Duration, done func() bool) bool {
	deadline, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if done() {
			return ctx.Err() == nil
		}
		select {
		case <-deadline.Done():
			return false
		case <-time.After(o.poll):
		}
	}
}

// sameMachine ignores what a restart changes.
func (s server) sameMachine(other server) bool {
	return s.name == other.name && s.address == other.address && s.hardware == other.hardware && s.controlPlane == other.controlPlane
}
