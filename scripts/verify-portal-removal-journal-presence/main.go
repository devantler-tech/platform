// Command verify-portal-removal-journal-presence checks the metadata of the
// dedicated paired-restore journal credential without reading its values.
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

	"github.com/devantler-tech/platform/internal/strictjson"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	journalNamespace = "business-site"
	journalSecret    = "portal-removal-fixture-journal-custody"
	journalPath      = "/api/v1/namespaces/" + journalNamespace + "/secrets/" + journalSecret
	metadataAccept   = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	maxMetadata      = 1 << 20
)

var (
	errMissing    = errors.New("journal credential record is missing")
	errUnverified = errors.New("journal credential record could not be verified")
)

func main() {
	if err := run(os.Getenv("KUBECONFIG")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Portal removal rehearsal journal credential record is present")
}

func run(kubeconfig string) error {
	if kubeconfig == "" {
		return errUnverified
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure {
		return errUnverified
	}
	server, err := url.Parse(config.Host)
	if err != nil || server.Scheme != "https" || server.Host == "" ||
		server.User != nil || server.Path != "" || server.RawQuery != "" || server.Fragment != "" {
		return errUnverified
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errUnverified
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return observeJournalCustody(ctx, client, server.String())
}

func observeJournalCustody(ctx context.Context, client *http.Client, host string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, host+journalPath, nil)
	if err != nil {
		return errUnverified
	}
	// No full-object fallback is allowed for this request.
	request.Header.Set("Accept", metadataAccept)
	reader := *client
	reader.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := reader.Do(request)
	if err != nil {
		return errUnverified
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotFound {
		return errUnverified
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetadata+1))
	if err != nil || len(body) > maxMetadata {
		return errUnverified
	}
	if response.StatusCode == http.StatusNotFound {
		var status metav1.Status
		if decode(body, &status) && status.Kind == "Status" && status.APIVersion == "v1" &&
			status.Status == metav1.StatusFailure && status.Reason == metav1.StatusReasonNotFound &&
			status.Code == http.StatusNotFound && status.Details != nil &&
			status.Details.Kind == "secrets" && status.Details.Name == journalSecret {
			return errMissing
		}
		return errUnverified
	}

	var object metav1.PartialObjectMetadata
	if !decode(body, &object) || object.Kind != "PartialObjectMetadata" ||
		object.APIVersion != "meta.k8s.io/v1" || object.Name != journalSecret ||
		object.Namespace != journalNamespace || object.UID == "" || object.ResourceVersion == "" ||
		object.DeletionTimestamp != nil {
		return errUnverified
	}
	return nil
}

func decode(body []byte, target any) bool {
	if strictjson.Validate(body, map[string][]string{
		"":         {"apiVersion", "kind", "metadata", "status", "reason", "code", "details"},
		"details":  {"name", "kind"},
		"metadata": {"name", "namespace", "uid", "resourceVersion", "deletionTimestamp"},
	}) != nil {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil
}
