// Command retire-storage-server takes the old storage servers out of service one by one
// (#5582):
//
//	empty   Longhorn copies every volume copy to another server while this one runs
//	keep    undoes the last empty
//	        then, with all of them empty, their pools are taken out of ksail.prod.yaml
//	remove  the remaining programs move away, the server leaves the load balancers, shuts down
//	        and is deleted at Hetzner. This also works during a backup: a program with a
//	        volume then moves once the backup has copied it
//
// A run takes one server and chooses it itself, always in the same order. Each step checks
// first that the one before it is complete, and changes nothing if not.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

// oldServer matches only the servers of the two storage pools that go away.
var oldServer = regexp.MustCompile(`^(autoscale-longhorn-v[12])-[0-9a-f]{1,16}$`)

// permanentServer matches the servers that take over.
var permanentServer = regexp.MustCompile(`^prod-worker-[0-9]+$`)

type operation struct {
	kube dynamic.Interface
	// hetzner is the provider's API address, and token its credential.
	hetzner, token string
	client         *http.Client
	node           string
	// pause is the wait between two looks at something that takes time.
	pause time.Duration
	// linger is how long open connections get to end once no load balancer uses the server, and
	// then how long the server gets to turn off.
	linger time.Duration
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected retire-storage-server workflows")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A backup takes about 35 minutes, and the server up to 10 to leave the load balancers and
	// turn off. The rest is for the programs that move last. The workflow stops 10 minutes later.
	ctx, cancel := context.WithTimeout(interrupted, 55*time.Minute)
	defer cancel()
	o := operation{
		kube: kube, hetzner: "https://api.hetzner.cloud/v1", token: os.Getenv("HCLOUD_TOKEN"),
		client: &http.Client{Timeout: 30 * time.Second}, pause: 10 * time.Second, linger: 5 * time.Minute,
	}
	if err := o.step(ctx, os.Args[1]); err != nil {
		return err
	}
	fmt.Printf("RETIRE_STORAGE_SERVER step=%s done\n", os.Args[1])
	return nil
}

func (o operation) step(ctx context.Context, name string) error {
	s, err := o.storage(ctx)
	if err != nil {
		return err
	}
	switch name {
	case "empty":
		o.node = s.next(func(server string) bool { return !s.leaving(server) || s.on(server) > 0 })
	case "keep":
		for _, server := range s.old() {
			if s.leaving(server) {
				o.node = server
			}
		}
	case "remove":
		o.node = s.next(func(string) bool { return true })
	default:
		return fmt.Errorf("%q is not a step", name)
	}
	if o.node == "" {
		return errors.New("no old storage server is left for this step")
	}
	switch name {
	case "empty":
		return o.empty(ctx)
	case "keep":
		return o.keep(ctx)
	default:
		if o.token == "" {
			return errors.New("the Hetzner credential is missing")
		}
		if gone, err := o.identified(ctx); err != nil {
			return err
		} else if gone {
			return o.forget(ctx)
		}
		// One run for both: a deploy fails while a server is closed for new programs. So it is
		// opened again if anything stops the run before the deletion.
		found, err := o.ready(ctx)
		if err != nil {
			return errors.Join(err, o.reopen(ctx))
		}
		if err := o.remove(ctx, found); errors.Is(err, errKept) {
			return errors.Join(err, o.reopen(ctx))
		} else if err != nil {
			return err
		}
		return nil
	}
}

// wait pauses, or stops when the run is cancelled or out of time.
func (o operation) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(o.pause):
		return nil
	}
}
