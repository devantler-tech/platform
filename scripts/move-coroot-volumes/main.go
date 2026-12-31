// Command move-coroot-volumes moves the five volumes of Coroot that are still on Hetzner storage to
// Longhorn V2: both ClickHouse members, both Coroot servers and Prometheus.
//
// Coroot stands still while it runs. The files are copied with the old volumes mounted read-only and
// compared completely. Then the names of the old claims are given to the new volumes. No old volume is
// changed or deleted: each stays with its data, and the new claim names it in an annotation.
//
// Until the first old claim is deleted, any error starts Coroot again on the old volumes. From then on
// a run only goes forward. A run that was stopped hard is finished by starting the workflow again.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// timeLimit is what the program gives itself. The workflow allows 20 minutes more.
	timeLimit = 100 * time.Minute
	// stopNeeds is the time that must be left before Coroot is stopped: for the copy, the swap or
	// the way back, and the start.
	stopNeeds = 65 * time.Minute
	copyLimit = 30 * time.Minute
	// swapLimit and startLimit also hold when the run was cancelled.
	swapLimit  = 10 * time.Minute
	startLimit = 15 * time.Minute
)

type operation struct {
	kube dynamic.Interface
	// pause is the wait between two looks at something that takes time.
	pause time.Duration
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "apply" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected move-coroot-volumes workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	config.Timeout = 30 * time.Second
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupted, timeLimit)
	defer cancel()
	if err := (operation{kube: kube, pause: 3 * time.Second}).move(ctx); err != nil {
		return err
	}
	fmt.Println("MOVE_COROOT_VOLUMES done")
	return nil
}

// move finds out how far an earlier run came and does the rest.
func (o operation) move(ctx context.Context) error {
	s, err := o.state(ctx)
	if err != nil {
		return err
	}
	switch {
	case s.done():
		// Only the start and the last check can be missing.
	case s.swapping():
		if err := errors.Join(o.allowed(ctx), o.declared(ctx)); err != nil {
			return err
		}
		if err := o.swap(ctx, s); err != nil {
			return err
		}
	default:
		if err := o.copyAndSwap(ctx, s); err != nil {
			return err
		}
	}
	return o.finish(ctx)
}

// copyAndSwap is the part from which there is a way back.
func (o operation) copyAndSwap(ctx context.Context, s state) error {
	stopped, err := o.stopped(ctx)
	if err != nil {
		return err
	}
	if err := o.check(ctx, s, stopped); err != nil {
		if stopped {
			return errors.Join(err, o.back(ctx))
		}
		return err
	}
	err = o.copies(ctx, &s, stopped)
	if err == nil {
		err = o.swap(ctx, s)
	}
	if err == nil {
		return nil
	}
	return errors.Join(err, o.back(ctx))
}

// copies makes the new volumes, stops Coroot, and copies.
func (o operation) copies(ctx context.Context, s *state, stopped bool) error {
	if err := o.prepare(ctx, s); err != nil {
		return fmt.Errorf("make the new volumes: %w", err)
	}
	if !stopped {
		if err := o.backedUp(ctx); err != nil {
			return err
		}
	}
	if deadline, set := ctx.Deadline(); set && time.Until(deadline) < stopNeeds {
		return errors.New("too little time is left to stop Coroot")
	}
	began := time.Now()
	if err := o.stop(ctx); err != nil {
		return fmt.Errorf("stop Coroot: %w", err)
	}
	copying, cancel := context.WithTimeout(ctx, copyLimit)
	defer cancel()
	if err := o.copy(copying); err != nil {
		return fmt.Errorf("copy the volumes: %w", err)
	}
	log.Printf("stopped and copied after %s", time.Since(began).Round(time.Second))
	return o.record(ctx, *s)
}

// errFinal marks an error that waiting does not solve.
var errFinal = errors.New("refused")

// until asks again until there is no error. When the time is up, it returns the last answer, and not
// that the time ended while it asked.
func (o operation) until(ctx context.Context, ask func() error) error {
	var last error
	for {
		err := ask()
		if err == nil || errors.Is(err, errFinal) {
			return err
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), last)
		case <-time.After(o.pause):
		}
	}
}

// uncancelled gives a step its own time, also when the run was cancelled.
func uncancelled(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), limit)
}
