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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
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
	credentialTimeout    = 90 * time.Second
	probeLogLimit        = 4096 // The payment page check can name sixteen pages.
	googleRuntimeImage   = "ghcr.io/devantler-tech/business-site@sha256:70870c6f7c1395822dd33fdc767868af2a14f7fb453cbf553d7bcc25ecc76ef7"
	iCloudRuntimeImage   = "ghcr.io/devantler-tech/business-site@sha256:a119e595f7278d98c43370aa3ad97c76fb057a392e300a1a3dac8b9e7fb178da"

	iCloudAcceptanceProvider  = "icloud-acceptance"
	companyStripeProvider     = "company-stripe-test"
	companyStripePaceProvider = "company-stripe-pace"
	companyStripePageProvider = "company-stripe-checkout"
	companyStripeRuntimeImage = "ghcr.io/devantler-tech/business-site@sha256:be509a1cdfd1f92e7b52443b4baa1fd9e4d8aa99663ab30157844c8f15c00489"
	// Business Site 3.140.0, the first release with the Pace check.
	companyStripePaceRuntimeImage = "ghcr.io/devantler-tech/business-site@sha256:f7bc408f4615bd0c7db33431c9601d7f89bf1a2df48e4122a70085e40edbc48d"
	// Business Site 3.159.0 opens and closes the payment pages.
	companyStripePageRuntimeImage = "ghcr.io/devantler-tech/business-site@sha256:86f1d394c873d6617b1693a9d20e2ebb8ec0118485f218fe17ad6b13bcbca43c"
)

//go:embed resources.yaml
var jobYAML string

//go:embed google-projection.yaml
var googleProjectionYAML string

//go:embed icloud-projection.yaml
var iCloudProjectionYAML string

//go:embed icloud-acceptance-projection.yaml
var iCloudAcceptanceProjectionYAML string

//go:embed stalwart-projection.yaml
var stalwartProjectionYAML string

//go:embed stripe-projection.yaml
var companyStripeProjectionYAML string

var (
	errProviderCheckFailed = errors.New("portal provider check failed")
	jobResource            = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	podResource            = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	policyResource         = schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}
	projectionResource     = schema.GroupVersionResource{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}
	runIDPattern           = regexp.MustCompile(`^[1-9][0-9]{0,14}$`)
	runtimeImage           = regexp.MustCompile(`^ghcr\.io/devantler-tech/business-site@sha256:[0-9a-f]{64}$`)
	// Every line the payment page check can print. None of them holds text from Stripe.
	paymentPageVerdict = regexp.MustCompile(`^(?:tax rate|(?:private|business|website with add-ons|app with add-ons|(?:Slow|Medium|Fast) Pace|EU company) ` +
		`(?:customer|(?:payment|subscription): (?:create|read|close|cannot confirm closure))): ` +
		`(?:the key is not permitted \(HTTP 40[13]\)|Stripe returned HTTP [1-5][0-9]{2}|Stripe request or reply failed|` +
		`unexpected (?:checkout session|monthly line|monthly amount|amount due))$`)
)

type providerCheck struct {
	provider   string
	image      string
	projection string
}

func selectProviderCheck(provider, stalwartDigest string) (providerCheck, error) {
	switch provider {
	case "google":
		return providerCheck{provider, googleRuntimeImage, googleProjectionYAML}, nil
	case "icloud":
		return providerCheck{provider, iCloudRuntimeImage, iCloudProjectionYAML}, nil
	case iCloudAcceptanceProvider:
		return providerCheck{provider, iCloudRuntimeImage, iCloudAcceptanceProjectionYAML}, nil
	case "stalwart":
		image := "ghcr.io/devantler-tech/business-site@" + stalwartDigest
		if !runtimeImage.MatchString(image) {
			return providerCheck{}, errors.New("the Stalwart check requires the approved serving image digest")
		}
		return providerCheck{provider, image, stalwartProjectionYAML}, nil
	case companyStripeProvider:
		return providerCheck{provider, companyStripeRuntimeImage, companyStripeProjectionYAML}, nil
	case companyStripePaceProvider:
		return providerCheck{provider, companyStripePaceRuntimeImage, companyStripeProjectionYAML}, nil
	case companyStripePageProvider:
		return providerCheck{provider, companyStripePageRuntimeImage, companyStripeProjectionYAML}, nil
	default:
		return providerCheck{}, errors.New("unknown portal provider check")
	}
}

func (c providerCheck) operation() string {
	switch c.provider {
	case iCloudAcceptanceProvider:
		return "icloud-calendar"
	case companyStripeProvider, companyStripePaceProvider, companyStripePageProvider:
		return companyStripeProvider // One key and one network policy serve all three.
	default:
		return c.provider + "-calendar"
	}
}

func (c providerCheck) command() string {
	switch c.provider {
	case iCloudAcceptanceProvider:
		return "icloud-calendar-acceptance"
	case companyStripePaceProvider, companyStripePageProvider:
		return c.provider
	default:
		return c.operation()
	}
}

// jobDeadline is how long the Job may run. The Pace check waits for Stripe to move a
// test clock through three renewals and stops itself after five minutes, then takes up to
// 20 seconds to delete the clock. The rest is for the credential and the image.
func (c providerCheck) jobDeadline() time.Duration {
	if c.provider == companyStripePaceProvider {
		return 7 * time.Minute
	}
	return 4 * time.Minute
}

func (c providerCheck) policyName() string {
	return "business-site-" + c.operation() + "-verifier"
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if os.Args[1] == companyStripeProvider {
		fmt.Println("Company Stripe Test mode tax rate verified and temporary resources removed")
		return
	}
	if os.Args[1] == companyStripePaceProvider {
		fmt.Println("Pace start, renewal, withdrawal and ending verified in company Stripe Test mode, and temporary resources removed")
		return
	}
	if os.Args[1] == companyStripePageProvider {
		fmt.Println("Payment pages checked and closed in company Stripe Test mode, and temporary resources removed")
		return
	}
	if os.Args[1] == "stalwart" {
		fmt.Println("Stalwart availability, appointment creation and cleanup verified")
		fmt.Printf("Serving Business Site digest verified before and after the check: %s\n", os.Getenv("STALWART_IMAGE_DIGEST"))
		return
	}
	if os.Args[1] == iCloudAcceptanceProvider {
		fmt.Println("iCloud booking availability markers verified and temporary resources removed")
		return
	}
	fmt.Println("Calendar free/busy verified and temporary resources removed")
}

func run() error {
	if len(os.Args) != 2 || os.Getenv("GITHUB_REPOSITORY") != "devantler-tech/platform" ||
		os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || os.Getenv("GITHUB_REF") != "refs/heads/main" ||
		os.Getenv("GITHUB_RUN_ATTEMPT") != "1" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("portal provider check requires a protected first-attempt dispatch")
	}
	check, err := selectProviderCheck(os.Args[1], os.Getenv("STALWART_IMAGE_DIGEST"))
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
		return errors.New("portal provider check Kubernetes transport unavailable")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	kube, err := dynamic.NewForConfigAndClient(config, client)
	if err != nil {
		return errors.New("portal provider check Kubernetes client unavailable")
	}
	metadataClient, err := rest.UnversionedRESTClientForConfigAndClient(metadata.ConfigFor(config), client)
	if err != nil {
		return errors.New("portal provider check Kubernetes metadata client unavailable")
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signalCtx, check.jobDeadline()+time.Minute)
	defer cancel()
	if check.provider == "stalwart" {
		if err := verifyStalwartServingImage(ctx, kube, check.image); err != nil {
			return err
		}
	}
	err = verifyProvider(ctx, kube, strictSecretMetadata(metadataClient), boundedProbeLogs(metadataClient), os.Getenv("GITHUB_RUN_ID"), check, credentialTimeout)
	if err != nil {
		return err
	}
	if check.provider == "stalwart" {
		return verifyStalwartServingImage(ctx, kube, check.image)
	}
	return nil
}

func productionConfig(path string) (*rest.Config, error) {
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path}, &clientcmd.ConfigOverrides{CurrentContext: productionContext},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return nil, errors.New("portal provider check Kubernetes configuration unavailable")
	}
	return config, nil
}

type secretPresence func(context.Context, string) (bool, error)
type probeLogReader func(context.Context, string) ([]byte, error)

// Request only the metadata representation and close the response without reading it.
func strictSecretMetadata(client *rest.RESTClient) secretPresence {
	return func(ctx context.Context, name string) (bool, error) {
		body, err := client.Get().AbsPath("/api/v1").Namespace(namespace).Resource("secrets").Name(name).
			SetHeader("Accept", secretMetadataAccept).MaxRetries(0).WarningHandlerWithContext(rest.NoWarnings{}).Stream(ctx)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, errors.New("portal provider check credential metadata unavailable")
		}
		_ = body.Close()
		return true, nil
	}
}

func boundedProbeLogs(client *rest.RESTClient) probeLogReader {
	return func(ctx context.Context, pod string) ([]byte, error) {
		// The API server expects JSON negotiation for Pod logs and streams a text response.
		body, err := client.Get().AbsPath("/api/v1").Namespace(namespace).Resource("pods").Name(pod).
			SubResource("log").Param("container", "verify").Param("limitBytes", strconv.Itoa(probeLogLimit)).
			SetHeader("Accept", "application/json").MaxRetries(0).WarningHandlerWithContext(rest.NoWarnings{}).Stream(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = body.Close() }()
		return io.ReadAll(io.LimitReader(body, probeLogLimit+1))
	}
}

func verifyProvider(ctx context.Context, kube dynamic.Interface, secretExists secretPresence, readLogs probeLogReader, runID string, check providerCheck, projectionTimeout time.Duration) (result error) {
	if !runIDPattern.MatchString(runID) {
		return errors.New("invalid portal provider check run ID")
	}
	name := check.operation() + "-check-" + runID
	bundle, err := decodeResources(name, check)
	if err != nil {
		return err
	}
	// Flux installs the DNS policy through the platform's normal admission
	// path. This runner only observes it before making any credential changes.
	policy, err := kube.Resource(policyResource).Namespace(namespace).Get(ctx, check.policyName(), metav1.GetOptions{})
	if err != nil {
		return errors.New("portal provider check network policy unavailable")
	}
	label, found, err := unstructured.NestedString(policy.Object, "spec", "endpointSelector", "matchLabels", "app.kubernetes.io/name")
	if err != nil || !found || label != check.policyName() {
		return errors.New("portal provider check network policy unavailable")
	}
	present, err := secretExists(ctx, name)
	if err != nil {
		return err
	}
	if present {
		return errors.New("portal provider check credential already exists")
	}

	jobs := kube.Resource(jobResource).Namespace(namespace)
	job, err := jobs.Create(ctx, bundle[0], metav1.CreateOptions{})
	if err != nil || job.GetName() != name || job.GetUID() == "" {
		return errors.New("could not create the portal provider check Job")
	}
	uid := job.GetUID()
	defer func() { result = errors.Join(result, removeProbe(ctx, kube, secretExists, name, uid)) }()

	// Keep the credential projection tied to the exact Job's lifetime.
	blockDeletion := true
	owner := metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: name, UID: uid, BlockOwnerDeletion: &blockDeletion}
	projection := bundle[1]
	projection.SetOwnerReferences([]metav1.OwnerReference{owner})
	projections := kube.Resource(projectionResource).Namespace(namespace)
	created, err := projections.Create(ctx, projection, metav1.CreateOptions{})
	if err != nil || created.GetName() != name || created.GetUID() == "" {
		return errors.New("could not create the portal provider check ExternalSecret")
	}
	// Stalwart can write a synthetic event. Keep its full Job lifetime so
	// cleanup cannot interrupt a booking that starts just as a credential arrives.
	if check.provider != "stalwart" {
		err = wait.PollUntilContextTimeout(ctx, time.Second, projectionTimeout, true, func(ctx context.Context) (bool, error) {
			present, err := secretExists(ctx, name)
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return present, err
		})
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return credentialProjectionFailure(ctx, projections, name, created.GetUID())
			}
			return err
		}
	}
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		current, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, errors.New("portal provider check Job status unavailable")
		}
		if current.GetUID() != uid {
			return false, errors.New("portal provider check Job identity changed")
		}
		complete, err := jobComplete(current)
		if !errors.Is(err, errProviderCheckFailed) {
			return complete, err
		}
		projected, projectionErr := secretExists(ctx, name)
		if projectionErr != nil {
			return false, err
		}
		if !projected {
			return false, errors.New("portal provider check credential projection missing at failure")
		}
		return false, probeFailure(ctx, kube, current, check, readLogs)
	})
}

func credentialProjectionFailure(ctx context.Context, projections dynamic.ResourceInterface, name string, uid types.UID) error {
	timeout := errors.New("portal provider check credential projection timed out")
	current, err := projections.Get(ctx, name, metav1.GetOptions{})
	if err != nil || current.GetUID() != uid {
		return timeout
	}
	conditions, _, err := unstructured.NestedSlice(current.Object, "status", "conditions")
	if err != nil {
		return timeout
	}
	for _, value := range conditions {
		condition, ok := value.(map[string]any)
		if ok && condition["type"] == "Ready" && condition["status"] == "False" && condition["reason"] == "SecretSyncedError" {
			// Provider diagnostic text may carry private data. Report only the status category.
			return fmt.Errorf("%w: secret controller reported a sync error", timeout)
		}
	}
	return timeout
}

// Only diagnose the pod controlled by this exact check, before removing it.
func probeFailure(ctx context.Context, kube dynamic.Interface, job *unstructured.Unstructured, check providerCheck, readLogs probeLogReader) error {
	selector, err := labels.ValidatedSelectorFromSet(labels.Set{"batch.kubernetes.io/controller-uid": string(job.GetUID())})
	if err != nil {
		return errProviderCheckFailed
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pods, err := kube.Resource(podResource).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String(), Limit: 2})
	if err != nil || len(pods.Items) != 1 || pods.GetContinue() != "" {
		return fmt.Errorf("%w: verifier pod could not be found", errProviderCheckFailed)
	}
	pod := &pods.Items[0]
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.UID != job.GetUID() || owner.APIVersion != "batch/v1" || owner.Kind != "Job" ||
		owner.Name != job.GetName() || pod.GetNamespace() != namespace || !strings.HasPrefix(pod.GetName(), job.GetName()+"-") {
		return fmt.Errorf("%w: verifier pod ownership could not be established", errProviderCheckFailed)
	}
	output, err := readLogs(ctx, pod.GetName())
	if err != nil || len(output) > probeLogLimit {
		return fmt.Errorf("%w: verifier output could not be read", errProviderCheckFailed)
	}
	verdict := providerFailureMessage(check.provider, string(output))
	if verdict == errProviderCheckFailed {
		return fmt.Errorf("%w: no recognized verifier verdict", verdict)
	}
	return verdict
}

func providerFailureMessage(provider, output string) error {
	message := strings.TrimSuffix(output, "\n")
	if provider == "stalwart" {
		switch message {
		case "could not verify Stalwart booking calendar":
			return fmt.Errorf("%w: Stalwart booking calendar verification failed", errProviderCheckFailed)
		case "could not confirm cleanup of the Stalwart test appointment":
			return fmt.Errorf("%w: Stalwart test appointment cleanup unconfirmed", errProviderCheckFailed)
		}
		return errProviderCheckFailed
	}
	if provider == companyStripeProvider {
		const prefix = "could not verify company Stripe Test mode: "
		switch message {
		case prefix + "credential projection unavailable":
			return fmt.Errorf("%w: credential projection unavailable", errProviderCheckFailed)
		case prefix + "restricted test key rejected":
			return fmt.Errorf("%w: restricted test key rejected", errProviderCheckFailed)
		case prefix + "test tax rate unavailable or unsuitable":
			return fmt.Errorf("%w: test tax rate unavailable or unsuitable", errProviderCheckFailed)
		}
		return errProviderCheckFailed
	}
	if provider == companyStripePaceProvider {
		return paceFailureMessage(message)
	}
	if provider == companyStripePageProvider {
		return paymentPageFailureMessage(message)
	}
	const google = "could not verify Google Calendar free/busy: "
	banner := google
	if provider == "icloud" || provider == iCloudAcceptanceProvider {
		banner = "could not verify iCloud Calendar free/busy: "
		// Only return fixed iCloud verifier verdicts. The underlying error may contain private data.
		for _, verdict := range [...]string{
			"availability endpoint resolution failed",
			"availability connection failed",
			"availability access refused",
			"availability report unsupported",
			"availability report rejected",
			"availability response unreadable",
			"availability response invalid",
			"calendar listing empty or invalid",
			"entry status unexpected",
			"entry address unexpected",
			"entry host unexpected",
			"entry version unexpected",
			"event set mismatch",
			"event recurrence not expanded",
			"event timing missing or repeated",
			"event timing unreadable",
			"event component unexpected",
			"event field unexpected",
			"event time not usable as UTC",
			"event start or end unusable",
			"calendar changed during the check",
			"expected busy interval absent",
		} {
			if message == banner+verdict {
				return fmt.Errorf("%w: %s", errProviderCheckFailed, verdict)
			}
		}
	}
	// Match the complete verifier verdict. Never forward log content verbatim.
	switch message {
	case banner + "credential projection unavailable":
		return fmt.Errorf("%w: credential projection unavailable", errProviderCheckFailed)
	case banner + "calendar configuration rejected":
		return fmt.Errorf("%w: calendar configuration rejected", errProviderCheckFailed)
	case banner + "availability query failed":
		return fmt.Errorf("%w: availability query failed", errProviderCheckFailed)
	case google + "calendar ID rejected":
		if provider == "google" {
			return fmt.Errorf("%w: calendar ID rejected", errProviderCheckFailed)
		}
	case google + "service-account key rejected":
		if provider == "google" {
			return fmt.Errorf("%w: service-account key rejected", errProviderCheckFailed)
		}
	}
	return errProviderCheckFailed
}

// paceSteps are the steps the Pace check names in its verdict.
var paceSteps = []string{
	"tax rate", "test clock", "prices", "customer", "subscription", "start in the first month", "first renewal",
	"start", "repeated start", "start before withdrawal", "withdrawal", "repeated withdrawal", "second renewal",
	"start after its renewal", "ending", "third renewal", "ending after its renewal", "cleanup",
}

// paceFailureMessage names the step that failed and whether the key lacks a permission.
// The rest of a verdict can hold text from Stripe, so it is never passed on.
func paceFailureMessage(message string) error {
	const prefix = "could not verify Pace renewals in company Stripe Test mode: "
	verdict, found := strings.CutPrefix(message, prefix)
	if !found {
		return errProviderCheckFailed
	}
	verdict, _, leftover := strings.Cut(verdict, "\ncleanup: ")
	remains := ""
	if leftover {
		remains = "; the test clock could not be deleted"
	}
	if strings.Contains(verdict, "\n") {
		return errProviderCheckFailed // More than one verdict: the output is not the verifier's own.
	}
	switch verdict {
	case "credential projection unavailable", "restricted test key rejected",
		"everything else passed, but Pace cannot start in the month after the order":
		return fmt.Errorf("%w: %s%s", errProviderCheckFailed, verdict, remains)
	}
	step, reason, found := strings.Cut(verdict, ": ")
	if !found || !slices.Contains(paceSteps, step) {
		return errProviderCheckFailed
	}
	if strings.HasPrefix(reason, "the key is not permitted") {
		return fmt.Errorf("%w: %s: the key is not permitted%s", errProviderCheckFailed, step, remains)
	}
	return fmt.Errorf("%w: %s%s", errProviderCheckFailed, step, remains)
}

// paymentPageFailureMessage names each page that failed and why. One unknown line means
// that the output is not the check's own, so nothing of it is passed on.
func paymentPageFailureMessage(message string) error {
	verdict, found := strings.CutPrefix(message, "could not verify payment pages in company Stripe Test mode: ")
	if !found {
		return errProviderCheckFailed
	}
	if verdict == "credential projection unavailable" || verdict == "restricted test key rejected" {
		return fmt.Errorf("%w: %s", errProviderCheckFailed, verdict)
	}
	steps := strings.Split(verdict, "\n")
	for i, step := range steps {
		if i == len(steps)-1 && step == context.DeadlineExceeded.Error() {
			steps[i] = "the check ran out of time"
			continue
		}
		if !paymentPageVerdict.MatchString(step) {
			return errProviderCheckFailed
		}
	}
	return fmt.Errorf("%w: %s", errProviderCheckFailed, strings.Join(steps, "; "))
}

func decodeResources(name string, check providerCheck) ([]*unstructured.Unstructured, error) {
	if !runtimeImage.MatchString(check.image) {
		return nil, errors.New("portal provider check requires an approved immutable image")
	}
	if strings.Count(jobYAML, googleRuntimeImage) != 1 {
		return nil, errors.New("portal provider check manifest has an unexpected image pin")
	}
	render := strings.NewReplacer(
		"RUN_RESOURCE_NAME", name,
		"CHECK_VERIFIER", check.policyName(),
		"CHECK_COMMAND", check.command(),
		"CHECK_OPERATION", check.operation(),
	)
	job := strings.Replace(jobYAML, googleRuntimeImage, check.image, 1)
	source := strings.NewReader(render.Replace(job + "---\n" + check.projection))
	decoder := yaml.NewYAMLOrJSONDecoder(source, 4096)
	var resources []*unstructured.Unstructured
	for _, kind := range []string{"Job", "ExternalSecret"} {
		var resource unstructured.Unstructured
		if err := decoder.Decode(&resource); err != nil || resource.GetKind() != kind ||
			resource.GetNamespace() != namespace || resource.GetName() != name {
			return nil, errors.New("invalid portal provider check manifest")
		}
		if kind == "Job" {
			if err := unstructured.SetNestedField(resource.Object, int64(check.jobDeadline().Seconds()), "spec", "activeDeadlineSeconds"); err != nil {
				return nil, errors.New("invalid portal provider check manifest")
			}
		}
		resources = append(resources, &resource)
	}
	if err := decoder.Decode(&unstructured.Unstructured{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected portal provider check manifest")
	}
	return resources, nil
}

func jobComplete(job *unstructured.Unstructured) (bool, error) {
	conditions, _, err := unstructured.NestedSlice(job.Object, "status", "conditions")
	if err != nil {
		return false, errors.New("portal provider check Job status invalid")
	}
	complete := false
	for _, value := range conditions {
		condition, ok := value.(map[string]any)
		if !ok {
			return false, errors.New("portal provider check Job status invalid")
		}
		if condition["status"] != "True" {
			continue
		}
		switch condition["type"] {
		case "Failed":
			return false, errProviderCheckFailed
		case "Complete":
			complete = true
		}
	}
	if !complete {
		return false, nil
	}
	succeeded, _, err := unstructured.NestedInt64(job.Object, "status", "succeeded")
	if err != nil || succeeded != 1 {
		return false, errors.New("portal provider check Job success count invalid")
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
		return errors.New("could not remove the owned portal provider check Job")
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
		return errors.New("portal provider check cleanup could not be verified")
	}
	return nil
}
