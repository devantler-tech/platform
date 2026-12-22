// Command verify-stalwart-generated-secrets checks the retired Stalwart bootstrap copies by metadata.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	operation      = "verify-stalwart-generated-secrets"
	workflow       = "devantler-tech/platform/.github/workflows/" + operation + ".yaml@refs/heads/main"
	secretPath     = "/api/v1/namespaces/private-mail/secrets/"
	metadataAccept = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("All three retired Stalwart bootstrap credential copies are absent.")
}

func run() error {
	kubeconfig := os.Getenv("KUBECONFIG")
	if len(os.Args) != 1 || kubeconfig == "" || os.Getenv("GITHUB_WORKFLOW_REF") != workflow ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" ||
		os.Getenv("PROD_OPERATION") != operation || os.Getenv("PROD_OPERATION_CONFIRM") != operation {
		return errors.New("credential verification requires its protected first-attempt dispatch")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure {
		return errors.New("production Kubernetes configuration unavailable")
	}
	server, err := url.Parse(config.Host)
	if err != nil || server.Scheme != "https" || server.Host == "" || server.User != nil ||
		server.Path != "" || server.ForceQuery || server.RawQuery != "" || server.Fragment != "" {
		return errors.New("production Kubernetes endpoint unavailable")
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("production Kubernetes transport unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return verifyRetiredCopies(ctx, client, server.String())
}

func verifyRetiredCopies(ctx context.Context, client *http.Client, server string) error {
	reader := *client
	reader.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var failures []error
	for _, name := range []string{"private-mail-generated-admin", "private-mail-generated-maintainer", "private-mail-generated-agent"} {
		if err := verifyAbsent(ctx, &reader, server, name); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}

func verifyAbsent(ctx context.Context, client *http.Client, server, name string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+secretPath+name, nil)
	if err != nil {
		return errors.New("could not construct the metadata request")
	}
	// Request metadata only and leave any present object's response body unread.
	req.Header.Set("Accept", metadataAccept)
	response, err := client.Do(req)
	if err != nil {
		return errors.New("could not read metadata")
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK:
		return errors.New("credential copy is still present")
	case http.StatusNotFound:
		var status metav1.Status
		if err := json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&status); err != nil ||
			status.APIVersion != "v1" || status.Kind != "Status" || status.Status != metav1.StatusFailure ||
			status.Reason != metav1.StatusReasonNotFound || status.Code != http.StatusNotFound ||
			status.Details == nil || status.Details.Kind != "secrets" || status.Details.Name != name {
			return errors.New("absence of the named credential copy could not be verified")
		}
		return nil
	default:
		return fmt.Errorf("metadata request returned HTTP %d", response.StatusCode)
	}
}
