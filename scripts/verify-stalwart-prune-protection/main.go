// Verify temporary prune protection on the last protected Stalwart resource.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	secretName     = "private-mail-settings"
	mailNamespace  = "private-mail"
	secretPath     = "/api/v1/namespaces/" + mailNamespace + "/secrets/" + secretName
	metadataAccept = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	maxMetadata    = 1 << 20
)

func main() {
	if err := run(os.Getenv("KUBECONFIG")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("STALWART_HANDOFF_PRUNE_PROTECTION=CONFIRMED")
}

func run(kubeconfig string) error {
	if kubeconfig == "" {
		return errors.New("protected Kubernetes configuration is unavailable")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure {
		return errors.New("protected Kubernetes configuration is unavailable")
	}
	server, err := url.Parse(config.Host)
	if err != nil || server.Scheme != "https" || server.Host == "" ||
		server.User != nil || server.Path != "" || server.RawQuery != "" || server.Fragment != "" {
		return errors.New("protected Kubernetes endpoint is invalid")
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("protected Kubernetes transport is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return verifyProtection(ctx, client, server.String())
}

func verifyProtection(ctx context.Context, client *http.Client, host string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, host+secretPath, nil)
	if err != nil {
		return errors.New("invalid metadata request")
	}
	// Deliberately omit the full-object fallback used by the generic metadata client.
	request.Header.Set("Accept", metadataAccept)
	reader := *client
	reader.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := reader.Do(request)
	if err != nil {
		return errors.New("metadata request failed")
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("metadata read refused (HTTP %d)", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxMetadata+1))
	if err != nil || len(data) > maxMetadata {
		return errors.New("metadata response is incomplete or oversized")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var object metav1.PartialObjectMetadata
	if decoder.Decode(&object) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		object.Kind != "PartialObjectMetadata" || object.APIVersion != "meta.k8s.io/v1" {
		return errors.New("response is not a single metadata object")
	}
	if object.Name != secretName || object.Namespace != mailNamespace ||
		object.UID == "" || object.ResourceVersion == "" || object.DeletionTimestamp != nil {
		return errors.New("metadata does not identify the live handoff object")
	}
	if object.Labels["kustomize.toolkit.fluxcd.io/name"] != "apps" ||
		object.Labels["kustomize.toolkit.fluxcd.io/namespace"] != "flux-system" ||
		object.Annotations["kustomize.toolkit.fluxcd.io/prune"] != "disabled" {
		return errors.New("the current Flux owner and prune protection were not both confirmed")
	}
	return nil
}
