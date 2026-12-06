// Command verify-portal-calendar runs the protected, one-shot production check.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	namespace            = "business-site"
	productionContext    = "admin@prod"
	secretMetadataAccept = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	googleRuntimeImage   = "ghcr.io/devantler-tech/business-site@sha256:4be08773120bf666e3deb503ccfa83057dd5d60be7454abcd63554d2dada30d6"
	iCloudRuntimeImage   = "ghcr.io/devantler-tech/business-site@sha256:4716ce3855fa6dd5b06b183448d84e1695151c7b521e6edcde7195610476b727"
	stalwartRuntimeImage = "ghcr.io/devantler-tech/business-site@sha256:593e470797800175d93d23c642104acc53572f390854398fed37e9e58573f76e"
)

//go:embed resources.yaml
var jobYAML string

//go:embed google-projection.yaml
var googleProjectionYAML string

//go:embed icloud-projection.yaml
var iCloudProjectionYAML string

//go:embed stalwart-projection.yaml
var stalwartProjectionYAML string

var (
	jobResource        = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	policyResource     = schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}
	projectionResource = schema.GroupVersionResource{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}
	runIDPattern       = regexp.MustCompile(`^[1-9][0-9]{0,14}$`)
	runtimeImage       = regexp.MustCompile(`^ghcr\.io/devantler-tech/business-site@sha256:[0-9a-f]{64}$`)
)

type calendarCheck struct {
	provider   string
	image      string
	projection string
}

func selectCalendarCheck(provider string) (calendarCheck, error) {
	switch provider {
	case "google":
		return calendarCheck{provider, googleRuntimeImage, googleProjectionYAML}, nil
	case "icloud":
		return calendarCheck{provider, iCloudRuntimeImage, iCloudProjectionYAML}, nil
	case "stalwart":
		return calendarCheck{provider, stalwartRuntimeImage, stalwartProjectionYAML}, nil
	default:
		return calendarCheck{}, errors.New("unknown calendar check")
	}
}

func (c calendarCheck) policyName() string {
	return "business-site-" + c.provider + "-calendar-verifier"
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if os.Args[1] == "stalwart" {
		fmt.Println("Stalwart availability and appointment creation and deletion verified")
	} else {
		fmt.Println("Calendar free/busy verified")
	}
	fmt.Println("Temporary verification resources removed")
}

func run() error {
	if len(os.Args) != 2 || os.Getenv("GITHUB_REPOSITORY") != "devantler-tech/platform" ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_REF") != "refs/heads/main" ||
		os.Getenv("GITHUB_RUN_ATTEMPT") != "1" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("calendar check requires a protected first-attempt dispatch")
	}
	check, err := selectCalendarCheck(os.Args[1])
	if err != nil {
		return err
	}
	config, err := productionConfig(os.Getenv("KUBECONFIG"))
	if err != nil {
		return err
	}
	config.Timeout = 15 * time.Second
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return errors.New("calendar check Kubernetes transport unavailable")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	kube, err := dynamic.NewForConfigAndClient(config, client)
	if err != nil {
		return errors.New("calendar check Kubernetes client unavailable")
	}
	metadataClient, err := rest.UnversionedRESTClientForConfigAndClient(metadata.ConfigFor(config), client)
	if err != nil {
		return errors.New("calendar check Kubernetes metadata client unavailable")
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signalCtx, 5*time.Minute)
	defer cancel()
	return verifyCalendar(ctx, kube, strictSecretMetadata(metadataClient), os.Getenv("GITHUB_RUN_ID"), check)
}

func productionConfig(path string) (*rest.Config, error) {
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path}, &clientcmd.ConfigOverrides{CurrentContext: productionContext},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return nil, errors.New("calendar check Kubernetes configuration unavailable")
	}
	return config, nil
}

type secretPresence func(context.Context, string) (bool, error)

// Request only the metadata representation and close the response without reading it.
func strictSecretMetadata(client *rest.RESTClient) secretPresence {
	return func(ctx context.Context, name string) (bool, error) {
		body, err := client.Get().AbsPath("/api/v1").Namespace(namespace).Resource("secrets").Name(name).
			SetHeader("Accept", secretMetadataAccept).MaxRetries(0).WarningHandlerWithContext(rest.NoWarnings{}).Stream(ctx)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, errors.New("calendar check credential metadata unavailable")
		}
		_ = body.Close()
		return true, nil
	}
}

func verifyCalendar(ctx context.Context, kube dynamic.Interface, secretExists secretPresence, runID string, check calendarCheck) (result error) {
	if !runIDPattern.MatchString(runID) {
		return errors.New("invalid calendar check run ID")
	}
	name := check.provider + "-calendar-check-" + runID
	bundle, err := decodeResources(name, check)
	if err != nil {
		return err
	}
	// Flux installs the DNS policy through the platform's normal admission
	// path. This runner only observes it before making any credential changes.
	policy, err := kube.Resource(policyResource).Namespace(namespace).Get(ctx, check.policyName(), metav1.GetOptions{})
	if err != nil {
		return errors.New("calendar check network policy unavailable")
	}
	label, found, err := unstructured.NestedString(policy.Object, "spec", "endpointSelector", "matchLabels", "app.kubernetes.io/name")
	if err != nil || !found || label != check.policyName() {
		return errors.New("calendar check network policy unavailable")
	}
	present, err := secretExists(ctx, name)
	if err != nil {
		return err
	}
	if present {
		return errors.New("calendar check credential already exists")
	}

	jobs := kube.Resource(jobResource).Namespace(namespace)
	job, err := jobs.Create(ctx, bundle[0], metav1.CreateOptions{})
	if err != nil || job.GetName() != name || job.GetUID() == "" {
		return errors.New("could not create the calendar check Job")
	}
	uid := job.GetUID()
	defer func() { result = errors.Join(result, removeProbe(ctx, kube, secretExists, name, uid)) }()

	// Keep the credential projection tied to the exact Job's lifetime.
	blockDeletion := true
	owner := metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: name, UID: uid, BlockOwnerDeletion: &blockDeletion}
	projection := bundle[1]
	projection.SetOwnerReferences([]metav1.OwnerReference{owner})
	if _, err := kube.Resource(projectionResource).Namespace(namespace).Create(ctx, projection, metav1.CreateOptions{}); err != nil {
		return errors.New("could not create the calendar check ExternalSecret")
	}
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		current, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, errors.New("calendar check Job status unavailable")
		}
		if current.GetUID() != uid {
			return false, errors.New("calendar check Job identity changed")
		}
		return jobComplete(current)
	})
}

func decodeResources(name string, check calendarCheck) ([]*unstructured.Unstructured, error) {
	if !runtimeImage.MatchString(check.image) {
		return nil, errors.New("calendar check requires an approved immutable image")
	}
	if strings.Count(jobYAML, googleRuntimeImage) != 1 {
		return nil, errors.New("calendar check manifest has an unexpected image pin")
	}
	render := strings.NewReplacer(
		"RUN_RESOURCE_NAME", name,
		"CALENDAR_VERIFIER", check.policyName(),
		"CALENDAR_PROVIDER", check.provider,
	)
	job := strings.Replace(jobYAML, googleRuntimeImage, check.image, 1)
	source := strings.NewReader(render.Replace(job + "---\n" + check.projection))
	decoder := yaml.NewYAMLOrJSONDecoder(source, 4096)
	var resources []*unstructured.Unstructured
	for _, kind := range []string{"Job", "ExternalSecret"} {
		var resource unstructured.Unstructured
		if err := decoder.Decode(&resource); err != nil || resource.GetKind() != kind ||
			resource.GetNamespace() != namespace || resource.GetName() != name {
			return nil, errors.New("invalid calendar check manifest")
		}
		resources = append(resources, &resource)
	}
	if err := decoder.Decode(&unstructured.Unstructured{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected calendar check manifest")
	}
	return resources, nil
}

func jobComplete(job *unstructured.Unstructured) (bool, error) {
	conditions, _, err := unstructured.NestedSlice(job.Object, "status", "conditions")
	if err != nil {
		return false, errors.New("calendar check Job status invalid")
	}
	complete := false
	for _, value := range conditions {
		condition, ok := value.(map[string]any)
		if !ok {
			return false, errors.New("calendar check Job status invalid")
		}
		if condition["status"] != "True" {
			continue
		}
		switch condition["type"] {
		case "Failed":
			return false, errors.New("calendar check failed")
		case "Complete":
			complete = true
		}
	}
	if !complete {
		return false, nil
	}
	succeeded, _, err := unstructured.NestedInt64(job.Object, "status", "succeeded")
	if err != nil || succeeded != 1 {
		return false, errors.New("calendar check Job success count invalid")
	}
	return true, nil
}

func removeProbe(parent context.Context, kube dynamic.Interface, secretExists secretPresence, name string, uid types.UID) error {
	// Cleanup must still run if the verification context was cancelled. The
	// Job's TTL and owner references are a fallback if the runner is lost.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 75*time.Second)
	defer cancel()
	policy := metav1.DeletePropagationForeground
	if err := kube.Resource(jobResource).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &policy,
	}); err != nil && !apierrors.IsNotFound(err) {
		return errors.New("could not remove the owned calendar check Job")
	}
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		for _, resource := range []schema.GroupVersionResource{jobResource, projectionResource} {
			_, err := kube.Resource(resource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
			if err == nil {
				return false, nil
			}
			if !apierrors.IsNotFound(err) {
				return false, err
			}
		}
		present, err := secretExists(ctx, name)
		return !present, err
	})
	if err != nil {
		return errors.New("calendar check cleanup could not be verified")
	}
	return nil
}
