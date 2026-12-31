package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientconfig "k8s.io/client-go/tools/clientcmd/api"
)

const (
	fixtureJobUID  = "4a453fd0-7445-4c63-ab48-584db2797e28"
	fixtureESOUID  = "91343276-e4c3-4f3a-ad3b-d38b6797843b"
	jobsURL        = "/apis/batch/v1/namespaces/business-site/jobs"
	projectionsURL = "/apis/external-secrets.io/v1/namespaces/business-site/externalsecrets"
)

func TestProbeSelectsTheExplicitProductionContext(t *testing.T) {
	for _, trial := range []struct {
		name       string
		production *clientconfig.Cluster
		wantError  bool
	}{
		{name: "production when another default is selected", production: &clientconfig.Cluster{Server: "https://production.example.test"}},
		{name: "missing production context", wantError: true},
		{name: "unencrypted production endpoint", production: &clientconfig.Cluster{Server: "http://production.example.test"}, wantError: true},
		{name: "unverified production TLS", production: &clientconfig.Cluster{Server: "https://production.example.test", InsecureSkipTLSVerify: true}, wantError: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			fixture := clientconfig.NewConfig()
			fixture.CurrentContext = "admin@other"
			fixture.Contexts[fixture.CurrentContext] = &clientconfig.Context{Cluster: "other"}
			fixture.Clusters["other"] = &clientconfig.Cluster{Server: "https://other.example.test"}
			if trial.production != nil {
				fixture.Contexts["admin@prod"] = &clientconfig.Context{Cluster: "production"}
				fixture.Clusters["production"] = trial.production
			}
			path := filepath.Join(t.TempDir(), "kubeconfig")
			if err := clientcmd.WriteToFile(*fixture, path); err != nil {
				t.Fatal(err)
			}
			config, err := productionConfig(path)
			if trial.wantError {
				if err == nil {
					t.Fatal("an unsafe production configuration was accepted")
				}
				return
			}
			if err != nil || config.Host != trial.production.Server {
				t.Fatalf("the production context was not selected: %v", err)
			}
		})
	}
}

func TestProbeUsesOnlyOwnedResources(t *testing.T) {
	for _, provider := range []string{"google", "icloud", iCloudAcceptanceProvider, "stalwart", "company-stripe-test", "company-stripe-pace", "company-stripe-checkout"} {
		t.Run(provider, func(t *testing.T) {
			testProbeResources(t, provider)
		})
	}
}

func testProbeResources(t *testing.T, provider string) {
	t.Helper()
	check, err := selectProviderCheck(provider, fixtureDigest())
	if err != nil {
		t.Fatal(err)
	}
	check.image = fixtureImage()
	operation := provider + "-calendar"
	diagnostic := "could not verify Google Calendar free/busy: availability query failed"
	detail := "availability query failed"
	switch provider {
	case "icloud", iCloudAcceptanceProvider:
		operation = "icloud-calendar"
		detail = "availability access refused"
		diagnostic = "could not verify iCloud Calendar free/busy: " + detail
	case "stalwart":
		diagnostic = "could not confirm cleanup of the Stalwart test appointment"
		detail = "Stalwart test appointment cleanup unconfirmed"
	case "company-stripe-test":
		operation = provider
		detail = "test tax rate unavailable or unsuitable"
		diagnostic = "could not verify company Stripe Test mode: " + detail
	case "company-stripe-pace":
		operation = "company-stripe-test"
		detail = "second renewal"
		diagnostic = "could not verify Pace renewals in company Stripe Test mode: second renewal: renewal amount unexpected"
	case "company-stripe-checkout":
		operation = "company-stripe-test"
		detail = "private payment: create: the key is not permitted (HTTP 403)"
		diagnostic = "could not verify payment pages in company Stripe Test mode: " + detail
	}
	command := operation
	switch provider {
	case iCloudAcceptanceProvider:
		command = "icloud-calendar-acceptance"
	case "company-stripe-pace", "company-stripe-checkout":
		command = provider
	}
	fixtureName := operation + "-check-108"
	policyName := "business-site-" + operation + "-verifier"
	policyURL := "/apis/cilium.io/v2/namespaces/business-site/ciliumnetworkpolicies/" + policyName
	secretURL := "/api/v1/namespaces/business-site/secrets/" + fixtureName
	podsURL := "/api/v1/namespaces/business-site/pods"
	podName := fixtureName + "-abcde"
	logURL := podsURL + "/" + podName + "/log"
	diagnostic += "\n"
	for _, trial := range []struct {
		name           string
		jobState       string
		jobUID         string
		preexisting    bool
		metadataDenied bool
		policyMissing  bool
		wrongSelector  bool
		projected      bool
		lateProjection bool
		syncError      bool
		foreignESO     bool
		foreignPod     bool
		podUnavailable bool
		log            string
		logUnavailable bool
		wantError      string
	}{
		{name: "verified", jobState: "Complete", jobUID: fixtureJobUID, projected: true},
		{name: "retries a pending projection", jobState: "Complete", jobUID: fixtureJobUID, projected: true, lateProjection: true},
		{name: "missing credential projection", jobState: "Failed", jobUID: fixtureJobUID, wantError: "portal provider check credential projection timed out"},
		{name: "controller sync error stays private", jobUID: fixtureJobUID, syncError: true, wantError: "portal provider check credential projection timed out: secret controller reported a sync error"},
		{name: "unrelated projection", jobUID: fixtureJobUID, syncError: true, foreignESO: true, wantError: "portal provider check credential projection timed out"},
		{name: "allowed verifier diagnostic", jobState: "Failed", jobUID: fixtureJobUID, projected: true, log: diagnostic, wantError: "portal provider check failed: " + detail},
		{name: "mixed output stays private", jobState: "Failed", jobUID: fixtureJobUID, projected: true, log: diagnostic + "private fixture output\n", wantError: "portal provider check failed: no recognized verifier verdict"},
		{name: "unrelated pod", jobState: "Failed", jobUID: fixtureJobUID, projected: true, foreignPod: true, log: diagnostic, wantError: "portal provider check failed: verifier pod ownership could not be established"},
		{name: "unavailable pod lookup stays private", jobState: "Failed", jobUID: fixtureJobUID, projected: true, podUnavailable: true, wantError: "portal provider check failed: verifier pod could not be found"},
		{name: "unavailable log stays private", jobState: "Failed", jobUID: fixtureJobUID, projected: true, logUnavailable: true, wantError: "portal provider check failed: verifier output could not be read"},
		{name: "oversize log stays private", jobState: "Failed", jobUID: fixtureJobUID, projected: true, log: strings.Repeat("x", probeLogLimit+1), wantError: "portal provider check failed: verifier output could not be read"},
		{name: "replaced job", jobState: "Complete", jobUID: "replacement", projected: true, wantError: "portal provider check Job identity changed\ncould not remove the owned portal provider check Job"},
		{name: "preexisting credential", preexisting: true, wantError: "portal provider check credential already exists"},
		{name: "metadata not available", metadataDenied: true, wantError: "portal provider check credential metadata unavailable"},
		{name: "missing platform network policy", policyMissing: true, wantError: "portal provider check network policy unavailable"},
		{name: "wrong policy selector", wrongSelector: true, wantError: "portal provider check network policy unavailable"},
	} {
		readOnly := provider != "stalwart"
		if !readOnly && (trial.syncError || trial.lateProjection) {
			continue
		}
		if !readOnly && trial.jobState == "Failed" && !trial.projected {
			trial.wantError = "portal provider check credential projection missing at failure"
		}
		t.Run(trial.name, func(t *testing.T) {
			var mutex sync.Mutex
			var calls []string
			deleted := false
			observedJob := false
			createdProjection := false
			projectionReads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				path := req.URL.Path
				mutex.Lock()
				defer mutex.Unlock()
				calls = append(calls, req.Method+" "+path)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && path == policyURL:
					if trial.policyMissing {
						fixtureNotFound(w)
						return
					}
					selector := policyName
					if trial.wrongSelector {
						selector = "business-site"
					}
					_, _ = fmt.Fprintf(w, `{"apiVersion":"cilium.io/v2","kind":"CiliumNetworkPolicy","metadata":{"name":%q,"namespace":"business-site"},"spec":{"endpointSelector":{"matchLabels":{"app.kubernetes.io/name":%q}}}}`, policyName, selector)
				case req.Method == http.MethodPost && path == jobsURL:
					obj := readFixtureObject(t, req)
					assertFixtureJob(t, obj, operation, command, fixtureName, policyName)
					obj.SetUID(fixtureJobUID)
					_ = json.NewEncoder(w).Encode(obj)
				case req.Method == http.MethodPost && path == projectionsURL:
					obj := readFixtureObject(t, req)
					owners := obj.GetOwnerReferences()
					if obj.GetName() != fixtureName || obj.GetNamespace() != "business-site" ||
						len(owners) != 1 || string(owners[0].UID) != fixtureJobUID || owners[0].Name != fixtureName ||
						owners[0].Kind != "Job" || owners[0].BlockOwnerDeletion == nil || !*owners[0].BlockOwnerDeletion {
						t.Error("dependent is missing the exact Job's foreground ownership")
					}
					if provider == iCloudAcceptanceProvider {
						store, _, _ := unstructured.NestedString(obj.Object, "spec", "secretStoreRef", "name")
						data, _, _ := unstructured.NestedSlice(obj.Object, "spec", "data")
						wantData := []any{
							map[string]any{
								"secretKey": "enrollment",
								"remoteRef": map[string]any{
									"key": "apps/business-site/portal-calendar-icloud", "property": "verification-json",
								},
							},
							map[string]any{
								"secretKey": "markers",
								"remoteRef": map[string]any{
									"key": "apps/business-site/portal-calendar-icloud", "property": "acceptance-markers-json",
								},
							},
						}
						if store != "business-site-icloud-calendar" || !reflect.DeepEqual(data, wantData) {
							t.Error("acceptance must read enrollment and markers from the same confined iCloud record")
						}
						engine, _, _ := unstructured.NestedString(obj.Object, "spec", "target", "template", "engineVersion")
						merge, _, _ := unstructured.NestedString(obj.Object, "spec", "target", "template", "mergePolicy")
						files, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "target", "template", "data")
						if engine != "v2" || merge != "Replace" || len(files) != 1 || files["icloud-calendar.json"] == "" {
							t.Error("acceptance must mount only the merged iCloud verification file")
						}
					}
					obj.SetUID(fixtureESOUID)
					createdProjection = true
					_ = json.NewEncoder(w).Encode(obj)
				case req.Method == http.MethodGet && path == projectionsURL+"/"+fixtureName && !deleted:
					uid := fixtureESOUID
					if trial.foreignESO {
						uid = "unrelated"
					}
					status, reason := "Unknown", "Pending"
					if trial.syncError {
						status, reason = "False", "SecretSyncedError"
					}
					_, _ = fmt.Fprintf(w, `{"apiVersion":"external-secrets.io/v1","kind":"ExternalSecret","metadata":{"name":%q,"namespace":"business-site","uid":%q},"status":{"conditions":[{"type":"Ready","status":%q,"reason":%q,"message":"private fixture text"}]}}`, fixtureName, uid, status, reason)
				case req.Method == http.MethodGet && path == jobsURL+"/"+fixtureName && !deleted:
					observedJob = true
					_, _ = fmt.Fprintf(w, `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":%q,"uid":%q},"status":{"succeeded":1,"conditions":[{"type":%q,"status":"True"}]}}`,
						fixtureName, trial.jobUID, trial.jobState)
				case req.Method == http.MethodGet && path == podsURL && observedJob && !deleted:
					if req.URL.Query().Get("labelSelector") != "batch.kubernetes.io/controller-uid="+fixtureJobUID || req.URL.Query().Get("limit") != "2" {
						t.Error("pod lookup was not limited to the exact Job")
					}
					if trial.podUnavailable {
						http.Error(w, "private fixture lookup error", http.StatusServiceUnavailable)
						return
					}
					ownerUID := fixtureJobUID
					if trial.foreignPod {
						ownerUID = "unrelated"
					}
					_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PodList","items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":%q,"namespace":"business-site","ownerReferences":[{"apiVersion":"batch/v1","kind":"Job","name":%q,"uid":%q,"controller":true}]}}]}`, podName, fixtureName, ownerUID)
				case req.Method == http.MethodGet && path == logURL && observedJob && !deleted:
					if req.URL.Query().Get("container") != "verify" || req.URL.Query().Get("limitBytes") != "4096" {
						t.Error("log read did not bound the verifier container and size")
					}
					if req.Header.Get("Accept") != "application/json" {
						http.Error(w, "unsupported Pod log request media type", http.StatusNotAcceptable)
						return
					}
					if trial.logUnavailable {
						http.Error(w, "private fixture transport error", http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "text/plain")
					_, _ = fmt.Fprint(w, trial.log)
				case req.Method == http.MethodDelete && path == jobsURL+"/"+fixtureName:
					obj := readFixtureObject(t, req)
					uid, _, _ := unstructured.NestedString(obj.Object, "preconditions", "uid")
					policy, _, _ := unstructured.NestedString(obj.Object, "propagationPolicy")
					if uid != fixtureJobUID || policy != "Foreground" {
						t.Error("cleanup did not carry the original Job UID and foreground propagation")
					}
					if trial.jobUID != fixtureJobUID {
						w.WriteHeader(http.StatusConflict)
						_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Conflict","code":409}`)
						return
					}
					deleted = true
					_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Success"}`)
				case req.Method == http.MethodGet && path == secretURL:
					if req.Header.Get("Accept") != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
						t.Error("cleanup requested more than Secret metadata")
					}
					if trial.projected && createdProjection && !deleted {
						projectionReads++
					}
					if trial.preexisting || (trial.projected && !deleted && projectionReads > 0 && (!trial.lateProjection || projectionReads > 1)) {
						_, _ = fmt.Fprint(w, `{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata"}`)
						return
					}
					if trial.metadataDenied {
						http.Error(w, "the requested representation is unavailable", http.StatusNotAcceptable)
						return
					}
					fixtureNotFound(w)
				case req.Method == http.MethodGet && (path == jobsURL+"/"+fixtureName || path == projectionsURL+"/"+fixtureName):
					fixtureNotFound(w)
				default:
					t.Errorf("unexpected request %s %s", req.Method, path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			config := &rest.Config{Host: server.URL}
			client, err := dynamic.NewForConfigAndClient(config, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			metadataClient, err := rest.UnversionedRESTClientForConfigAndClient(metadata.ConfigFor(config), server.Client())
			if err != nil {
				t.Fatal(err)
			}
			projectionTimeout := 250 * time.Millisecond
			if trial.projected {
				projectionTimeout = 5 * time.Second
			}
			err = verifyProvider(t.Context(), client, strictSecretMetadata(metadataClient), boundedProbeLogs(metadataClient), "108", check, projectionTimeout)
			if trial.wantError == "" && err != nil || trial.wantError != "" && (err == nil || err.Error() != trial.wantError) {
				t.Fatalf("check returned %v, want %q", err, trial.wantError)
			}
			want := []string{"GET " + policyURL}
			if !trial.policyMissing && !trial.wrongSelector {
				want = append(want, "GET "+secretURL)
			}
			if !trial.policyMissing && !trial.wrongSelector && !trial.preexisting && !trial.metadataDenied {
				want = append(want, "POST "+jobsURL, "POST "+projectionsURL)
				if readOnly {
					want = append(want, "GET "+secretURL)
					if trial.lateProjection {
						want = append(want, "GET "+secretURL)
					}
				}
				if !readOnly || trial.projected {
					want = append(want, "GET "+jobsURL+"/"+fixtureName)
					if trial.jobState == "Failed" {
						want = append(want, "GET "+secretURL)
						if trial.projected {
							want = append(want, "GET "+podsURL)
							if !trial.foreignPod && !trial.podUnavailable {
								want = append(want, "GET "+logURL)
							}
						}
					}
				} else {
					want = append(want, "GET "+projectionsURL+"/"+fixtureName)
				}
				want = append(want, "DELETE "+jobsURL+"/"+fixtureName)
				if trial.jobUID == fixtureJobUID {
					want = append(want, "GET "+jobsURL+"/"+fixtureName, "GET "+projectionsURL+"/"+fixtureName, "GET "+secretURL)
				}
			}
			mutex.Lock()
			defer mutex.Unlock()
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("production operation scope = %v, want %v", calls, want)
			}
		})
	}
}

func TestProbeRejectsMalformedRunIDBeforeAccess(t *testing.T) {
	err := verifyProvider(t.Context(), nil, nil, nil, "../a-shared-resource", providerCheck{}, credentialTimeout)
	if err == nil || !strings.Contains(err.Error(), "invalid portal provider check run ID") {
		t.Fatal("invalid run ID admitted")
	}
}

func TestGoogleCredentialFailureReportsOnlyAnExactFieldVerdict(t *testing.T) {
	const google = "could not verify Google Calendar free/busy: "
	const icloud = "could not verify iCloud Calendar free/busy: "
	const generic = "portal provider check failed"
	for _, trial := range []struct {
		name, provider, log, want string
	}{
		{"calendar ID", "google", google + "calendar ID rejected\n", generic + ": calendar ID rejected"},
		{"service-account key", "google", google + "service-account key rejected\n", generic + ": service-account key rejected"},
		{"legacy verifier", "google", google + "calendar configuration rejected\n", generic + ": calendar configuration rejected"},
		{"another provider", "icloud", google + "calendar ID rejected\n", generic},
		{"altered provider prefix", "icloud", icloud + "service-account key rejected\n", generic},
		{"extra field value", "google", google + "calendar ID rejected: private fixture value\n", generic},
		{"additional line", "google", google + "service-account key rejected\nprivate fixture value\n", generic},
	} {
		t.Run(trial.name, func(t *testing.T) {
			err := providerFailureMessage(trial.provider, trial.log)
			if !errors.Is(err, errProviderCheckFailed) || err.Error() != trial.want {
				t.Fatal("wrong protected calendar failure verdict")
			}
		})
	}
}

func TestICloudFailureReportsOnlyExactProviderVerdicts(t *testing.T) {
	const prefix = "could not verify iCloud Calendar free/busy: "
	const generic = "portal provider check failed"
	for _, verdict := range []string{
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
		"availability query failed",
	} {
		t.Run(verdict, func(t *testing.T) {
			err := providerFailureMessage("icloud", prefix+verdict+"\n")
			if !errors.Is(err, errProviderCheckFailed) || err.Error() != generic+": "+verdict {
				t.Fatal("wrong protected iCloud failure verdict")
			}
		})
	}
	for _, trial := range []struct {
		name, provider, log string
	}{
		{"another provider", "google", prefix + "availability access refused\n"},
		{"altered provider prefix", "icloud", "could not verify Google Calendar free/busy: availability access refused\n"},
		{"extended verdict", "icloud", prefix + "availability access refused: private fixture value\n"},
		{"additional line", "icloud", prefix + "availability access refused\nprivate fixture value\n"},
		{"unknown verdict", "icloud", prefix + "private fixture value\n"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if err := providerFailureMessage(trial.provider, trial.log); err != errProviderCheckFailed {
				t.Fatal("unexpected output escaped the protected iCloud failure verdict")
			}
		})
	}
}

func TestStalwartFailureDistinguishesUnconfirmedAppointmentCleanup(t *testing.T) {
	const verify = "could not verify Stalwart booking calendar"
	const cleanup = "could not confirm cleanup of the Stalwart test appointment"
	const generic = "portal provider check failed"
	for _, trial := range []struct {
		name, provider, log, want string
	}{
		{"verification", "stalwart", verify + "\n", generic + ": Stalwart booking calendar verification failed"},
		{"cleanup", "stalwart", cleanup + "\n", generic + ": Stalwart test appointment cleanup unconfirmed"},
		{"private detail", "stalwart", cleanup + ": private fixture value\n", generic},
		{"additional line", "stalwart", cleanup + "\nprivate fixture value\n", generic},
		{"other provider", "icloud", cleanup + "\n", generic},
	} {
		t.Run(trial.name, func(t *testing.T) {
			got := providerFailureMessage(trial.provider, trial.log)
			if !errors.Is(got, errProviderCheckFailed) || got.Error() != trial.want {
				t.Fatal("wrong protected Stalwart failure verdict")
			}
		})
	}
}

func TestGoogleProbeKeepsTheOriginalConnection(t *testing.T) {
	const name = "google-calendar-check-108"
	check, err := selectProviderCheck("google", "")
	if err != nil {
		t.Fatal(err)
	}
	resources, err := decodeResources(name, check)
	if err != nil {
		t.Fatal(err)
	}
	projection := resources[1]
	store, _, _ := unstructured.NestedString(projection.Object, "spec", "secretStoreRef", "name")
	data, _, _ := unstructured.NestedSlice(projection.Object, "spec", "data")
	wantData := []any{
		map[string]any{"secretKey": "calendar_id", "remoteRef": map[string]any{
			"key": "apps/business-site/portal-calendar-google", "property": "calendar-id",
		}},
		map[string]any{"secretKey": "service_account_json", "remoteRef": map[string]any{
			"key": "apps/business-site/portal-calendar-google", "property": "service-account-json",
		}},
	}
	if store != "openbao" || !reflect.DeepEqual(data, wantData) {
		t.Fatal("the Google check lost its original staged connection")
	}
}

func TestDedicatedCalendarProbesUseOnlyTheirOwnCredential(t *testing.T) {
	for _, provider := range []string{"icloud", "stalwart"} {
		t.Run(provider, func(t *testing.T) {
			check, err := selectProviderCheck(provider, fixtureDigest())
			if err != nil {
				t.Fatal(err)
			}
			if !runtimeImage.MatchString(check.image) {
				t.Fatal("portal provider check must use an immutable Business Site image")
			}
			check.image = fixtureImage()
			assertDedicatedProjection(t, check)
		})
	}
}

func assertDedicatedProjection(t *testing.T, check providerCheck) {
	t.Helper()
	name := check.provider + "-calendar-check-108"
	storeName := "business-site-" + check.provider + "-calendar"
	resources, err := decodeResources(name, check)
	if err != nil {
		t.Fatal(err)
	}
	job, projection := resources[0], resources[1]
	assertFixtureJob(t, job, check.provider+"-calendar", check.provider+"-calendar", name, storeName+"-verifier")
	store, _, _ := unstructured.NestedString(projection.Object, "spec", "secretStoreRef", "name")
	kind, _, _ := unstructured.NestedString(projection.Object, "spec", "secretStoreRef", "kind")
	immutable, _, _ := unstructured.NestedBool(projection.Object, "spec", "target", "immutable")
	refresh, _, _ := unstructured.NestedString(projection.Object, "spec", "refreshPolicy")
	target, _, _ := unstructured.NestedString(projection.Object, "spec", "target", "name")
	data, _, _ := unstructured.NestedSlice(projection.Object, "spec", "data")
	wantData := []any{map[string]any{
		"secretKey": check.provider + "-calendar.json",
		"remoteRef": map[string]any{
			"key": "apps/business-site/portal-calendar-" + check.provider, "property": "verification-json",
		},
	}}
	if store != storeName || kind != "SecretStore" || !immutable || refresh != "CreatedOnce" || target != name || !reflect.DeepEqual(data, wantData) {
		t.Fatal("the portal provider check does not use its isolated policy and exact immutable projection")
	}
}

func TestProbeRejectsAnUnapprovedProviderOrImageBeforeAccess(t *testing.T) {
	if _, err := selectProviderCheck("../other", ""); err == nil {
		t.Fatal("unknown calendar provider was selected")
	}
	check, err := selectProviderCheck("icloud", "")
	if err != nil {
		t.Fatal(err)
	}
	check.image = "ghcr.io/devantler-tech/business-site:latest"
	if err := verifyProvider(t.Context(), nil, nil, nil, "108", check, credentialTimeout); err == nil ||
		err.Error() != "portal provider check requires an approved immutable image" {
		t.Fatal("an unpinned runtime passed the check")
	}
}

func TestCalendarJobTemplatePinsItsImage(t *testing.T) {
	if strings.Count(jobYAML, "\n          image: "+googleRuntimeImage+"\n") != 1 {
		t.Fatal("the static calendar Job manifest must pin its container image")
	}
}

func fixtureImage() string {
	return "ghcr.io/devantler-tech/business-site@" + fixtureDigest()
}

func fixtureDigest() string {
	return "sha256:" + strings.Repeat("a", 64)
}

func assertFixtureJob(t *testing.T, obj *unstructured.Unstructured, operation, command, fixtureName, policyName string) {
	t.Helper()
	pod := []string{"spec", "template", "spec"}
	token, tokenConfigured, tokenErr := unstructured.NestedBool(obj.Object, append(pod, "automountServiceAccountToken")...)
	containers, _, _ := unstructured.NestedSlice(obj.Object, append(pod, "containers")...)
	podLabel, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "metadata", "labels", "app.kubernetes.io/name")
	if tokenErr != nil || !tokenConfigured || token || len(containers) != 1 || obj.GetName() != fixtureName || obj.GetNamespace() != "business-site" {
		t.Error("unexpected Job identity, token or container count")
		return
	}
	if podLabel != policyName {
		t.Error("the Job is not selected by the platform network policy")
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Error("missing verifier container")
		return
	}
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	image, _, _ := unstructured.NestedString(container, "image")
	ttl, _, _ := unstructured.NestedInt64(obj.Object, "spec", "ttlSecondsAfterFinished")
	volumes, _, _ := unstructured.NestedSlice(obj.Object, append(pod, "volumes")...)
	mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
	file := operation + ".json"
	wantVolumes := []any{map[string]any{
		"name": "provider-credential",
		"secret": map[string]any{
			"secretName": fixtureName, "defaultMode": int64(0400),
			"items": []any{map[string]any{"key": file, "path": file}},
		},
	}}
	wantMounts := []any{map[string]any{
		"name": "provider-credential", "mountPath": "/run/provider-check", "readOnly": true,
	}}
	if !reflect.DeepEqual(volumes, wantVolumes) || !reflect.DeepEqual(mounts, wantMounts) || container["env"] != nil || container["envFrom"] != nil {
		t.Error("the verifier must receive only its own read-only projection")
	}
	if !reflect.DeepEqual(args, []string{"--verify-" + command + "-projection", "/run/provider-check/" + file}) ||
		image != fixtureImage() || ttl <= 0 {
		t.Error("the Job does not run the pinned verifier with automatic cleanup")
	}
}

func readFixtureObject(t *testing.T, req *http.Request) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	if err := json.NewDecoder(req.Body).Decode(obj); err != nil {
		t.Error(err)
	}
	return obj
}

func fixtureNotFound(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`)
}
