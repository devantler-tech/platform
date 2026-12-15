// retire-kagent-orphan-service handles the one abandoned GitHub relay Service.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	namespace   = "kagent-credentials"
	target      = "github-upstream"
	proxy       = "model-proxy"
	servicePath = "/api/v1/namespaces/" + namespace + "/services/" + target
	inventoryID = namespace + "_" + target + "__Service"
	// Fingerprint of the exact Service from the rejected rollout.
	targetIdentity  = "522d7bb46a28789092e1a101601ccb92cdda50cf0f1d58dcabb47399632028a2"
	pruneAnnotation = "kustomize.toolkit.fluxcd.io/prune"
	fluxNamespace   = "flux-system"
)

var (
	artifactRevision = regexp.MustCompile(`^latest@sha256:[0-9a-f]{64}$`)
	listenerPort     = regexp.MustCompile(`(^|[^0-9])8082([^0-9]|$)`)
)

type resource struct {
	Metadata struct {
		Name, Namespace, UID, ResourceVersion string
		Generation                            int64
		Annotations, Labels                   map[string]string
		DeletionTimestamp                     *time.Time
		Finalizers                            []string
		OwnerReferences                       []struct{ APIVersion, Kind, Name, UID string }
	}
	Spec   json.RawMessage
	Data   map[string]string
	Ports  []json.RawMessage
	Status struct {
		ObservedGeneration                         int64
		LastAppliedRevision, LastAttemptedRevision string
		Conditions                                 []struct {
			Type, Status       string
			ObservedGeneration int64
		}
		Artifact  struct{ Revision string }
		Inventory struct{ Entries []struct{ ID string } }
	}
}

type servicePort struct {
	Name, Protocol string
	Port           int
	TargetPort     string
}

type serviceSpec struct {
	Type, ClusterIP, ExternalName string
	ExternalIPs                   []string
	Selector                      map[string]string
	Ports                         []servicePort
}

type kubectl func(context.Context, []byte, ...string) ([]byte, error)

func native(ctx context.Context, body []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--request-timeout=12s"}, args...)...)
	if body != nil {
		cmd.Stdin = bytes.NewReader(body)
	}
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s %s: %w", args[0], args[1], err)
	}
	return output, nil
}

func get(ctx context.Context, call kubectl, args ...string) (resource, bool, error) {
	var result resource
	raw, err := call(ctx, nil, append([]string{"get", "-o", "json"}, args...)...)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return result, false, err
	}
	err = json.Unmarshal(raw, &result)
	return result, err == nil, err
}

func list(ctx context.Context, call kubectl, args ...string) ([]resource, error) {
	raw, err := call(ctx, nil, append([]string{"get", "-o", "json"}, args...)...)
	if err != nil {
		return nil, err
	}
	var result struct {
		Metadata struct{ Continue, ResourceVersion string }
		Items    []resource
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result.Metadata.Continue != "" || result.Items == nil {
		return nil, errors.New("incomplete resource list")
	}
	return result.Items, nil
}

func current(r resource, condition string) bool {
	return r.Metadata.Generation > 0 && r.Status.ObservedGeneration == r.Metadata.Generation &&
		slices.ContainsFunc(r.Status.Conditions, func(c struct {
			Type, Status       string
			ObservedGeneration int64
		}) bool {
			return c.Type == condition && c.Status == "True" && c.ObservedGeneration == r.Metadata.Generation
		})
}

func verifiedFlux(ctx context.Context, call kubectl) (string, error) {
	source, found, err := get(ctx, call, "ocirepositories.source.toolkit.fluxcd.io", fluxNamespace, "-n", fluxNamespace)
	if err != nil || !found || !current(source, "Ready") || !current(source, "SourceVerified") ||
		!artifactRevision.MatchString(source.Status.Artifact.Revision) {
		return "", errors.New("cannot verify the current Flux source")
	}
	revision := source.Status.Artifact.Revision
	roots, err := list(ctx, call, "kustomizations.kustomize.toolkit.fluxcd.io", "-A")
	if err != nil {
		return "", err
	}

	platformRoots := 0
	infrastructure := false
	for _, root := range roots {
		for _, entry := range root.Status.Inventory.Entries {
			if entry.ID == inventoryID {
				return "", errors.New("target Service is present in a Flux inventory")
			}
		}
		var spec struct {
			SourceRef struct{ Kind, Name, Namespace string }
		}
		if err := json.Unmarshal(root.Spec, &spec); err != nil || spec.SourceRef.Name == "" {
			return "", errors.New("cannot establish Flux inventory source")
		}
		ref := spec.SourceRef
		if root.Metadata.Namespace != fluxNamespace || ref.Kind != "OCIRepository" ||
			ref.Name != fluxNamespace || (ref.Namespace != "" && ref.Namespace != fluxNamespace) {
			continue
		}
		if !current(root, "Ready") || root.Status.LastAppliedRevision != revision || root.Status.LastAttemptedRevision != revision {
			return "", errors.New("a Platform Flux inventory is not current")
		}
		platformRoots++
		infrastructure = infrastructure || root.Metadata.Name == "infrastructure"
	}
	if platformRoots < 12 || !infrastructure {
		return "", errors.New("incomplete Platform Flux inventory")
	}
	return revision, nil
}

func checkService(s resource, fingerprint string) error {
	m := s.Metadata
	digest := sha256.Sum256([]byte(m.UID))
	if m.Namespace != namespace || m.Name != target || hex.EncodeToString(digest[:]) != fingerprint ||
		m.ResourceVersion == "" || m.DeletionTimestamp != nil || len(m.OwnerReferences) > 0 || len(m.Finalizers) > 0 ||
		m.Annotations[pruneAnnotation] != "disabled" || m.Labels["kustomize.toolkit.fluxcd.io/name"] != "infrastructure" ||
		m.Labels["kustomize.toolkit.fluxcd.io/namespace"] != fluxNamespace {
		return errors.New("target Service identity or ownership changed")
	}
	var spec serviceSpec
	expected := servicePort{Name: target, Protocol: "TCP", Port: 8082, TargetPort: target}
	if json.Unmarshal(s.Spec, &spec) != nil || spec.Type != "ClusterIP" || spec.ClusterIP == "" || spec.ClusterIP == "None" ||
		spec.ExternalName != "" || len(spec.ExternalIPs) != 0 || !slices.Equal(spec.Ports, []servicePort{expected}) ||
		!maps.Equal(spec.Selector, map[string]string{"app.kubernetes.io/name": proxy}) {
		return errors.New("target Service exposure or selector changed")
	}
	return nil
}

func referencesTarget(raw []byte) bool {
	return bytes.Contains(bytes.ToLower(raw), []byte(target))
}

func checkBackends(ctx context.Context, call kubectl, s resource) error {
	endpoints, err := list(ctx, call, "endpointslices.discovery.k8s.io", "-n", namespace, "-l", "kubernetes.io/service-name="+target)
	if err != nil {
		return err
	}
	for _, endpoint := range endpoints {
		owners := endpoint.Metadata.OwnerReferences
		if len(endpoint.Ports) != 0 || len(owners) != 1 || owners[0].UID != s.Metadata.UID ||
			owners[0].APIVersion != "v1" || owners[0].Kind != "Service" || owners[0].Name != target {
			return errors.New("an EndpointSlice has resolved ports or different custody")
		}
	}
	config, found, err := get(ctx, call, "configmap", proxy, "-n", namespace)
	envoy := []byte(config.Data["envoy.yaml"])
	if err != nil || !found || len(envoy) == 0 || referencesTarget(envoy) || listenerPort.Match(envoy) {
		return errors.New("the model proxy configuration is missing or could serve the Service")
	}
	deployment, found, err := get(ctx, call, "deployment.apps", proxy, "-n", namespace)
	if err != nil || !found || len(deployment.Spec) == 0 || referencesTarget(deployment.Spec) || listenerPort.Match(deployment.Spec) {
		return errors.New("the model proxy deployment is missing or could serve the Service")
	}
	pods, err := list(ctx, call, "pods", "-n", namespace, "-l", "app.kubernetes.io/name="+proxy)
	if err != nil || len(pods) == 0 {
		return errors.New("could not establish the model proxy pod set")
	}
	for _, pod := range pods {
		if len(pod.Spec) == 0 || referencesTarget(pod.Spec) || listenerPort.Match(pod.Spec) {
			return errors.New("a selected pod could serve the Service")
		}
	}
	return nil
}

func checkConsumers(ctx context.Context, call kubectl) error {
	for _, kind := range []string{
		"agents.api.kagent.dev", "agenttemplates.api.kagent.dev", "egresspolicies.api.kagent.dev",
		"harnesses.api.kagent.dev", "modelconfigs.api.kagent.dev", "modelproviderconfigs.api.kagent.dev",
		"remotemcpservers.api.kagent.dev", "sandboxtemplates.api.kagent.dev",
		"httproutes.gateway.networking.k8s.io", "grpcroutes.gateway.networking.k8s.io",
		"tcproutes.gateway.networking.k8s.io", "tlsroutes.gateway.networking.k8s.io", "udproutes.gateway.networking.k8s.io",
	} {
		objects, err := list(ctx, call, kind, "-A")
		if err != nil {
			return err
		}
		for _, object := range objects {
			if len(object.Spec) == 0 || referencesTarget(object.Spec) {
				return fmt.Errorf("%s has a candidate reference or an unreadable spec", kind)
			}
		}
	}
	return nil
}

func checkSource(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "git", "grep", "-qFi", "-e", target, "HEAD", "--", "k8s")
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return errors.New("current Git source declares the Service or could not be read")
	}
	return nil
}

func markedService(ctx context.Context, call kubectl) (resource, bool, error) {
	return get(ctx, call, "service", target, "-n", namespace, "--ignore-not-found")
}

func run(ctx context.Context, call kubectl, mode string) error {
	if mode != "observe" && mode != "retire" {
		return errors.New("invalid recovery mode")
	}
	revision, err := verifiedFlux(ctx, call)
	if err != nil {
		return err
	}
	service, found, err := markedService(ctx, call)
	if err != nil {
		return err
	}
	if !found {
		fmt.Println("Service already absent.")
		return nil
	}
	if err := checkService(service, targetIdentity); err != nil {
		return err
	}
	if err := checkConsumers(ctx, call); err != nil {
		return err
	}
	if err := checkBackends(ctx, call, service); err != nil {
		return err
	}
	latest, err := verifiedFlux(ctx, call)
	if err != nil || latest != revision {
		return errors.New("verified Flux state changed during the operation")
	}
	if mode == "observe" {
		fmt.Println("Verified orphaned Service identity, no resolved backend ports, and no configured consumers.")
		return nil
	}
	if err := deleteService(ctx, call, service); err != nil {
		return err
	}
	_, found, err = markedService(ctx, call)
	if err != nil || found {
		return errors.New("cannot verify that the Service was deleted")
	}
	fmt.Println("Service retired and verified absent.")
	return nil
}

func deleteService(ctx context.Context, call kubectl, service resource) error {
	uid := types.UID(service.Metadata.UID)
	options := metav1.DeleteOptions{
		TypeMeta:      metav1.TypeMeta{APIVersion: "v1", Kind: "DeleteOptions"},
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &service.Metadata.ResourceVersion},
	}
	body, err := json.Marshal(options)
	if err != nil {
		return err
	}
	_, err = call(ctx, body, "delete", "--raw="+servicePath, "-f", "-")
	return err
}

func main() {
	if len(os.Args) != 2 || !slices.Contains([]string{"observe", "retire"}, os.Args[1]) {
		fmt.Fprintln(os.Stderr, "expected observe or retire")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := checkSource(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := run(ctx, native, os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
