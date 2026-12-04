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
	fixtureName    = "google-calendar-check-108"
	fixtureJobUID  = "4a453fd0-7445-4c63-ab48-584db2797e28"
	jobsURL        = "/apis/batch/v1/namespaces/business-site/jobs"
	policiesURL    = "/apis/cilium.io/v2/namespaces/business-site/ciliumnetworkpolicies"
	projectionsURL = "/apis/external-secrets.io/v1/namespaces/business-site/externalsecrets"
	secretURL      = "/api/v1/namespaces/business-site/secrets/" + fixtureName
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
	for _, trial := range []struct {
		name           string
		jobState       string
		jobUID         string
		preexisting    bool
		metadataDenied bool
		policyDenied   bool
		wantError      string
	}{
		{name: "verified", jobState: "Complete", jobUID: fixtureJobUID},
		{name: "provider failure", jobState: "Failed", jobUID: fixtureJobUID, wantError: "calendar check failed"},
		{name: "replaced job", jobState: "Complete", jobUID: "replacement", wantError: "calendar check Job identity changed"},
		{name: "preexisting credential", preexisting: true, wantError: "calendar check credential already exists"},
		{name: "metadata not available", metadataDenied: true, wantError: "calendar check credential metadata unavailable"},
		{name: "network policy refused before projection", jobUID: fixtureJobUID, policyDenied: true, wantError: "could not create the calendar check CiliumNetworkPolicy"},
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
				case req.Method == http.MethodPost && path == jobsURL:
					obj := readFixtureObject(t, req)
					assertFixtureJob(t, obj)
					obj.SetUID(fixtureJobUID)
					_ = json.NewEncoder(w).Encode(obj)
				case req.Method == http.MethodPost && (path == projectionsURL || path == policiesURL):
					obj := readFixtureObject(t, req)
					owners := obj.GetOwnerReferences()
					if obj.GetName() != fixtureName || obj.GetNamespace() != "business-site" ||
						len(owners) != 1 || string(owners[0].UID) != fixtureJobUID || owners[0].Name != fixtureName ||
						owners[0].Kind != "Job" || owners[0].BlockOwnerDeletion == nil || !*owners[0].BlockOwnerDeletion {
						t.Error("dependent is missing the exact Job's foreground ownership")
					}
					if path == policiesURL && trial.policyDenied {
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
						return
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
				case req.Method == http.MethodGet && (path == jobsURL+"/"+fixtureName ||
					path == projectionsURL+"/"+fixtureName || path == policiesURL+"/"+fixtureName):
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
			err = verifyCalendar(t.Context(), client, strictSecretMetadata(metadataClient), "108")
			if trial.wantError == "" && err != nil || trial.wantError != "" && (err == nil || !strings.Contains(err.Error(), trial.wantError)) {
				t.Fatalf("check returned %v, want %q", err, trial.wantError)
			}
			want := []string{"GET " + secretURL}
			if !trial.preexisting && !trial.metadataDenied {
				want = append(want, "POST "+jobsURL, "POST "+policiesURL)
				if !trial.policyDenied {
					want = append(want, "POST "+projectionsURL, "GET "+jobsURL+"/"+fixtureName)
				}
				want = append(want, "DELETE "+jobsURL+"/"+fixtureName)
				if trial.jobUID == fixtureJobUID {
					want = append(want, "GET "+jobsURL+"/"+fixtureName, "GET "+policiesURL+"/"+fixtureName,
						"GET "+projectionsURL+"/"+fixtureName, "GET "+secretURL)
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
	err := verifyCalendar(t.Context(), nil, nil, "../a-shared-resource")
	if err == nil || !strings.Contains(err.Error(), "invalid calendar check run ID") {
		t.Fatal("invalid run ID admitted")
	}
}

func assertFixtureJob(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	pod := []string{"spec", "template", "spec"}
	token, _, _ := unstructured.NestedBool(obj.Object, append(pod, "automountServiceAccountToken")...)
	containers, _, _ := unstructured.NestedSlice(obj.Object, append(pod, "containers")...)
	if token || len(containers) != 1 || obj.GetName() != fixtureName || obj.GetNamespace() != "business-site" {
		t.Error("unexpected Job identity, token or container count")
		return
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Error("missing verifier container")
		return
	}
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	image, _, _ := unstructured.NestedString(container, "image")
	ttl, _, _ := unstructured.NestedInt64(obj.Object, "spec", "ttlSecondsAfterFinished")
	if !reflect.DeepEqual(args, []string{"--verify-google-calendar-projection", "/run/calendar-check/google-calendar.json"}) ||
		!strings.HasPrefix(image, "ghcr.io/devantler-tech/business-site@sha256:") || ttl <= 0 {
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
