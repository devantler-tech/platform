package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientconfig "k8s.io/client-go/tools/clientcmd/api"
)

const (
	fixtureJobUID  = "4a453fd0-7445-4c63-ab48-584db2797e28"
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
	for _, provider := range []string{"google", "icloud", "stalwart"} {
		t.Run(provider, func(t *testing.T) {
			testProbeResources(t, provider)
		})
	}
}

func testProbeResources(t *testing.T, provider string) {
	t.Helper()
	check, err := selectCalendarCheck(provider)
	if err != nil {
		t.Fatal(err)
	}
	check.image = fixtureImage()
	fixtureName := provider + "-calendar-check-108"
	policyName := "business-site-" + provider + "-calendar-verifier"
	policyURL := "/apis/cilium.io/v2/namespaces/business-site/ciliumnetworkpolicies/" + policyName
	secretURL := "/api/v1/namespaces/business-site/secrets/" + fixtureName
	for _, trial := range []struct {
		name           string
		jobState       string
		jobUID         string
		preexisting    bool
		metadataDenied bool
		policyMissing  bool
		wrongSelector  bool
		wantError      string
	}{
		{name: "verified", jobState: "Complete", jobUID: fixtureJobUID},
		{name: "provider failure", jobState: "Failed", jobUID: fixtureJobUID, wantError: "calendar check failed"},
		{name: "replaced job", jobState: "Complete", jobUID: "replacement", wantError: "calendar check Job identity changed"},
		{name: "preexisting credential", preexisting: true, wantError: "calendar check credential already exists"},
		{name: "metadata not available", metadataDenied: true, wantError: "calendar check credential metadata unavailable"},
		{name: "missing platform network policy", policyMissing: true, wantError: "calendar check network policy unavailable"},
		{name: "wrong policy selector", wrongSelector: true, wantError: "calendar check network policy unavailable"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			var mutex sync.Mutex
			var calls []string
			deleted := false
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
					assertFixtureJob(t, obj, provider, fixtureName, policyName)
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
					_ = json.NewEncoder(w).Encode(obj)
				case req.Method == http.MethodGet && path == jobsURL+"/"+fixtureName && !deleted:
					_, _ = fmt.Fprintf(w, `{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":%q,"uid":%q},"status":{"succeeded":1,"conditions":[{"type":%q,"status":"True"}]}}`,
						fixtureName, trial.jobUID, trial.jobState)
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
					if trial.preexisting {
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
			err = verifyCalendar(t.Context(), client, strictSecretMetadata(metadataClient), "108", check)
			if trial.wantError == "" && err != nil || trial.wantError != "" && (err == nil || !strings.Contains(err.Error(), trial.wantError)) {
				t.Fatalf("check returned %v, want %q", err, trial.wantError)
			}
			want := []string{"GET " + policyURL}
			if !trial.policyMissing && !trial.wrongSelector {
				want = append(want, "GET "+secretURL)
			}
			if !trial.policyMissing && !trial.wrongSelector && !trial.preexisting && !trial.metadataDenied {
				want = append(want, "POST "+jobsURL, "POST "+projectionsURL, "GET "+jobsURL+"/"+fixtureName, "DELETE "+jobsURL+"/"+fixtureName)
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
	err := verifyCalendar(t.Context(), nil, nil, "../a-shared-resource", calendarCheck{})
	if err == nil || !strings.Contains(err.Error(), "invalid calendar check run ID") {
		t.Fatal("invalid run ID admitted")
	}
}

func TestGoogleProbeKeepsTheOriginalConnection(t *testing.T) {
	const name = "google-calendar-check-108"
	check, err := selectCalendarCheck("google")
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
			check, err := selectCalendarCheck(provider)
			if err != nil {
				t.Fatal(err)
			}
			if !runtimeImage.MatchString(check.image) {
				t.Fatal("calendar check must use an immutable Business Site image")
			}
			check.image = fixtureImage()
			assertDedicatedProjection(t, check)
		})
	}
}

func assertDedicatedProjection(t *testing.T, check calendarCheck) {
	t.Helper()
	name := check.provider + "-calendar-check-108"
	storeName := "business-site-" + check.provider + "-calendar"
	resources, err := decodeResources(name, check)
	if err != nil {
		t.Fatal(err)
	}
	job, projection := resources[0], resources[1]
	assertFixtureJob(t, job, check.provider, name, storeName+"-verifier")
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
		t.Fatal("the calendar check does not use its isolated policy and exact immutable projection")
	}
}

func TestProbeRejectsAnUnapprovedProviderOrImageBeforeAccess(t *testing.T) {
	if _, err := selectCalendarCheck("../other"); err == nil {
		t.Fatal("unknown calendar provider was selected")
	}
	check, err := selectCalendarCheck("icloud")
	if err != nil {
		t.Fatal(err)
	}
	check.image = "ghcr.io/devantler-tech/business-site:latest"
	if err := verifyCalendar(t.Context(), nil, nil, "108", check); err == nil ||
		err.Error() != "calendar check requires an approved immutable image" {
		t.Fatal("an unpinned runtime passed the check")
	}
}

func TestCalendarJobTemplatePinsItsImage(t *testing.T) {
	if strings.Count(jobYAML, "\n          image: "+googleRuntimeImage+"\n") != 1 {
		t.Fatal("the static calendar Job manifest must pin its container image")
	}
}

func fixtureImage() string {
	return "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("a", 64)
}

func assertFixtureJob(t *testing.T, obj *unstructured.Unstructured, provider, fixtureName, policyName string) {
	t.Helper()
	pod := []string{"spec", "template", "spec"}
	token, _, _ := unstructured.NestedBool(obj.Object, append(pod, "automountServiceAccountToken")...)
	containers, _, _ := unstructured.NestedSlice(obj.Object, append(pod, "containers")...)
	podLabel, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "metadata", "labels", "app.kubernetes.io/name")
	if token || len(containers) != 1 || obj.GetName() != fixtureName || obj.GetNamespace() != "business-site" {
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
	if !reflect.DeepEqual(args, []string{"--verify-" + provider + "-calendar-projection", "/run/calendar-check/" + provider + "-calendar.json"}) ||
		image != fixtureImage() || ttl <= 0 {
		t.Error("the Job does not run the pinned calendar-only verifier with automatic cleanup")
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
