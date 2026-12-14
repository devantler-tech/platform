// Command handoff-github-credential-owner transfers the create-only token
// destination to its new Flux owner using Kubernetes metadata only.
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
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	secretName      = "brokered-github-credentials"
	secretNamespace = "github-config"
	secretPath      = "/api/v1/namespaces/" + secretNamespace + "/secrets/" + secretName
	metadataAccept  = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	sourcePath      = "/apis/source.toolkit.fluxcd.io/v1/namespaces/flux-system/ocirepositories/flux-system"
	stagePath       = "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/flux-system/kustomizations/"
	previousOwner   = "apps"
	nextOwner       = "infrastructure-operations"
	ownerKey        = "kustomize.toolkit.fluxcd.io/name"
	namespaceKey    = "kustomize.toolkit.fluxcd.io/namespace"
	pruneKey        = "kustomize.toolkit.fluxcd.io/prune"
	ssaKey          = "kustomize.toolkit.fluxcd.io/ssa"
	secretEntry     = secretNamespace + "_" + secretName + "__Secret"
)

var (
	errUnverified = errors.New("credential ownership could not be verified")
	ociRevision   = regexp.MustCompile(`^latest@sha256:[0-9a-f]{64}$`)
)

type fluxStatus struct {
	Metadata metav1.ObjectMeta
	Spec     struct {
		Suspend   bool
		URL       string
		Verify    struct{ Provider string }
		SourceRef struct{ Kind, Name, Namespace string }
	}
	Status struct {
		ObservedGeneration    int64
		Conditions            []metav1.Condition
		LastAppliedRevision   string
		LastAttemptedRevision string
		Artifact              struct{ Revision string }
		Inventory             struct{ Entries []struct{ ID, V string } }
	}
}

func main() {
	if len(os.Args) != 2 || (os.Args[1] != "protect" && os.Args[1] != "finish") {
		fmt.Fprintln(os.Stderr, "expected protect or finish")
		os.Exit(2)
	}
	if err := run(os.Getenv("KUBECONFIG"), os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Verified the metadata-only GitHub credential handoff")
}

func run(kubeconfig, phase string) error {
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
	host, err := url.Parse(config.Host)
	if err != nil || host.Scheme != "https" || host.Host == "" ||
		host.User != nil || host.Path != "" || host.RawQuery != "" || host.Fragment != "" {
		return errUnverified
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errUnverified
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return handoff(ctx, client, host.String(), phase)
}

func handoff(ctx context.Context, client *http.Client, host, phase string) error {
	if err := verifyInventories(ctx, client, host, phase); err != nil {
		return err
	}
	live, err := readMetadata(ctx, client, host, http.MethodGet, nil)
	if err != nil || live.Labels[ownerKey] != previousOwner {
		return errUnverified
	}
	patch, err := metadataPatch(live, phase)
	if err != nil {
		return err
	}
	if len(patch) == 0 {
		return nil
	}
	result, err := readMetadata(ctx, client, host, http.MethodPatch, patch)
	if err != nil || result.UID != live.UID {
		return errUnverified
	}
	if phase == "protect" && result.Labels[ownerKey] == previousOwner && result.Annotations[pruneKey] == "disabled" {
		return nil
	}
	if phase == "finish" && result.Labels[ownerKey] == nextOwner && result.Annotations[pruneKey] == "" {
		return nil
	}
	return errUnverified
}

type operation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

func metadataPatch(live metav1.PartialObjectMetadata, phase string) ([]byte, error) {
	prunePath := "/metadata/annotations/" + strings.ReplaceAll(pruneKey, "/", "~1")
	ownerPath := "/metadata/labels/" + strings.ReplaceAll(ownerKey, "/", "~1")
	patch := []operation{
		{Op: "test", Path: "/metadata/uid", Value: live.UID},
		{Op: "test", Path: "/metadata/resourceVersion", Value: live.ResourceVersion},
	}
	switch {
	case phase == "protect" && live.Annotations[pruneKey] == "disabled":
		return nil, nil
	case phase == "protect" && live.Annotations[pruneKey] == "":
		patch = append(patch, operation{Op: "add", Path: prunePath, Value: "disabled"})
	case phase == "finish" && live.Annotations[pruneKey] == "disabled":
		patch = append(patch,
			operation{Op: "replace", Path: ownerPath, Value: nextOwner},
			operation{Op: "remove", Path: prunePath})
	default:
		return nil, errUnverified
	}
	return json.Marshal(patch)
}

func readMetadata(ctx context.Context, client *http.Client, host, method string, patch []byte) (metav1.PartialObjectMetadata, error) {
	var object metav1.PartialObjectMetadata
	body, err := request(ctx, client, method, host+secretPath, metadataAccept, patch)
	if err != nil {
		return object, err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&object) != nil || decoder.Decode(new(any)) != io.EOF ||
		object.Kind != "PartialObjectMetadata" || object.APIVersion != "meta.k8s.io/v1" ||
		object.Name != secretName || object.Namespace != secretNamespace || object.UID == "" || object.ResourceVersion == "" ||
		object.DeletionTimestamp != nil || object.Labels[namespaceKey] != "flux-system" || object.Annotations[ssaKey] != "IfNotPresent" {
		return object, errUnverified
	}
	return object, nil
}

func verifyInventories(ctx context.Context, client *http.Client, host, phase string) error {
	var source fluxStatus
	if readFlux(ctx, client, host+sourcePath, &source) != nil ||
		source.Metadata.Name != "flux-system" || source.Metadata.Namespace != "flux-system" ||
		source.Spec.URL != "oci://ghcr.io/devantler-tech/platform/manifests" || source.Spec.Verify.Provider != "cosign" ||
		!source.ready("Ready") || !source.ready("SourceVerified") || !ociRevision.MatchString(source.Status.Artifact.Revision) {
		return errUnverified
	}
	revision := source.Status.Artifact.Revision
	owner, err := inventoryCount(ctx, client, host, previousOwner, revision)
	if err != nil {
		return err
	}
	if phase == "protect" && owner == 1 {
		return nil
	}
	if phase == "finish" && owner == 0 {
		adopted, err := inventoryCount(ctx, client, host, nextOwner, revision)
		if err == nil && adopted == 1 {
			return nil
		}
	}
	return errUnverified
}

func inventoryCount(ctx context.Context, client *http.Client, host, name, revision string) (int, error) {
	var stage fluxStatus
	if readFlux(ctx, client, host+stagePath+name, &stage) != nil ||
		stage.Metadata.Name != name || stage.Metadata.Namespace != "flux-system" ||
		stage.Spec.SourceRef.Kind != "OCIRepository" || stage.Spec.SourceRef.Name != "flux-system" ||
		(stage.Spec.SourceRef.Namespace != "" && stage.Spec.SourceRef.Namespace != "flux-system") ||
		!stage.ready("Ready") || stage.Status.LastAppliedRevision != revision || stage.Status.LastAttemptedRevision != revision ||
		len(stage.Status.Inventory.Entries) == 0 {
		return 0, errUnverified
	}
	count := 0
	for _, entry := range stage.Status.Inventory.Entries {
		if entry.ID != secretEntry {
			continue
		}
		if entry.V != "v1" {
			return 0, errUnverified
		}
		count++
	}
	return count, nil
}

func (s fluxStatus) ready(kind string) bool {
	if s.Metadata.DeletionTimestamp != nil || s.Spec.Suspend || s.Metadata.Generation < 1 ||
		s.Status.ObservedGeneration != s.Metadata.Generation {
		return false
	}
	for _, condition := range s.Status.Conditions {
		if condition.Type == kind {
			return condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == s.Metadata.Generation
		}
	}
	return false
}

func readFlux(ctx context.Context, client *http.Client, url string, status *fluxStatus) error {
	body, err := request(ctx, client, http.MethodGet, url, "application/json", nil)
	if err != nil || json.Unmarshal(body, status) != nil {
		return errUnverified
	}
	return nil
}

func request(ctx context.Context, client *http.Client, method, url, accept string, patch []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(patch))
	if err != nil {
		return nil, errUnverified
	}
	req.Header.Set("Accept", accept)
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/json-patch+json")
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, errUnverified
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, errUnverified
	}
	const limit = 2 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, errUnverified
	}
	return body, nil
}
