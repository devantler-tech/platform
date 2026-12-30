// Command retire-storage-server takes one of the old storage servers out of service,
// one step per run (#5582):
//
//	empty   Longhorn copies every volume copy to another server while this one runs
//	keep    undoes empty
//	        then the pool of the server is taken out of ksail.prod.yaml
//	drain   the remaining programs move to other servers
//	remove  the server is deleted at Hetzner
//
// Each step checks first that the one before it is complete, and changes nothing if not.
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
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 3 || !oldServer.MatchString(os.Args[2]) || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected retire-storage-server workflow with a step and an old storage server")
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
	ctx, cancel := context.WithTimeout(interrupted, 40*time.Minute)
	defer cancel()
	o := operation{
		kube: kube, hetzner: "https://api.hetzner.cloud/v1", token: os.Getenv("HCLOUD_TOKEN"),
		client: &http.Client{Timeout: 30 * time.Second}, node: os.Args[2], pause: 10 * time.Second,
	}
	if err := o.step(ctx, os.Args[1]); err != nil {
		return err
	}
	fmt.Printf("RETIRE_STORAGE_SERVER step=%s done\n", os.Args[1])
	return nil
}

func (o operation) step(ctx context.Context, name string) error {
	switch name {
	case "empty":
		return o.empty(ctx)
	case "keep":
		return o.keep(ctx)
	case "drain":
		return o.drain(ctx)
	case "remove":
		return o.remove(ctx)
	default:
		return fmt.Errorf("%q is not a step", name)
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
