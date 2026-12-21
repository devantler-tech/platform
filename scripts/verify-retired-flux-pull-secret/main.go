// Command verify-retired-flux-pull-secret proves absence of the old Flux bootstrap Secret.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	operation = "verify-retired-flux-pull-secret"
	workflow  = "devantler-tech/platform/.github/workflows/" + operation + ".yaml@refs/heads/main"

	secretName     = "ksail-registry-credentials"
	secretPath     = "/api/v1/namespaces/flux-system/secrets/" + secretName
	acceptMetadata = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Verified the retired Flux bootstrap pull Secret is absent.")
}

func run() error {
	kubeconfig := os.Getenv("KUBECONFIG")
	if len(os.Args) != 1 || kubeconfig == "" || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("PROD_OPERATION") != operation || os.Getenv("PROD_OPERATION_CONFIRM") != operation {
		return errors.New("retired Secret inventory requires its protected first-attempt dispatch")
	}

	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("production Kubernetes transport unavailable")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return verifyAbsent(ctx, client, config.Host)
}

func verifyAbsent(ctx context.Context, client *http.Client, host string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(host, "/")+secretPath, nil)
	if err != nil {
		return errors.New("could not construct the retired Secret metadata request")
	}
	// Deliberately omit the full-object fallback from the Accept header.
	req.Header.Set("Accept", acceptMetadata)
	response, err := client.Do(req)
	if err != nil {
		return errors.New("could not read retired Secret metadata")
	}
	// Closing releases the transport. The receipt is based on the status response.
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode == http.StatusOK {
		// Existence is enough to withhold the absence receipt. Read no object body.
		return errors.New("retired Flux bootstrap pull Secret is still present")
	}
	if response.StatusCode != http.StatusNotFound {
		return fmt.Errorf("retired Secret metadata request returned HTTP %d", response.StatusCode)
	}

	// An unrelated proxy or API 404 is not proof about this object.
	var status metav1.Status
	if err := json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&status); err != nil ||
		status.APIVersion != "v1" || status.Kind != "Status" || status.Reason != metav1.StatusReasonNotFound ||
		status.Code != http.StatusNotFound || status.Details == nil ||
		status.Details.Kind != "secrets" || status.Details.Name != secretName {
		return errors.New("metadata response did not confirm absence of the named Secret")
	}
	return nil
}
