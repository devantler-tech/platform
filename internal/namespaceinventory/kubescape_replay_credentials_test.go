package namespaceinventory

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func TestKubescapeReplayAdmissionRequiresItsExactConfirmedDispatch(t *testing.T) {
	for _, trial := range []struct {
		name, confirmation, originalRun string
		want                            string
	}{
		{name: "exact dispatch reaches fixed credential validation", confirmation: KubescapeReplayOperation + ":" + strings.Repeat("a", 64),
			want: "fixed benchmark admission credentials and direct IPv4 peer are required"},
		{name: "missing digest", confirmation: KubescapeReplayOperation, want: "protected Kubescape replay admission dispatch is unverified"},
		{name: "previous run", confirmation: KubescapeReplayOperation + ":" + strings.Repeat("a", 64), originalRun: "99",
			want: "protected Kubescape replay admission dispatch is unverified"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := nativeSeedAdmissionDispatch()
			env["LONGHORN_V2_OPERATION"], env["LONGHORN_V2_CONFIRM"] = KubescapeReplayOperation, trial.confirmation
			// A dispatched run reaches validation but cannot load a secret
			// or contact a peer from this fixture.
			env["KUBECONFIG"] = ""
			_, _, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] },
				netip.MustParseAddr("203.0.113.10"), trial.originalRun)
			if err == nil || err.Error() != trial.want {
				t.Fatalf("admission dispatch error = %v, want %q", err, trial.want)
			}
		})
	}
}

func TestDirectKubescapeReplayOnlyForwardsScopedDryRunsAndMetadataReads(t *testing.T) {
	const root = "https://203.0.113.10:6443"
	const run = "71234567890"
	const namespace = "/api/v1/namespaces/" + KubescapeReplayNamespacePrefix + run
	for _, trial := range []struct {
		method, path, accept string
		want                 bool
	}{
		{http.MethodPost, namespace + "/pods?dryRun=All", "application/json", true},
		{http.MethodPost, namespace + "/pods", "application/json", false},
		{http.MethodPost, namespace + "/pods?dryRun=All&fieldValidation=Ignore", "application/json", false},
		{http.MethodPost, namespace + "/secrets?dryRun=All", "application/json", false},
		{http.MethodPost, "/api/v1/namespaces/" + KubescapeReplayNamespacePrefix + "99/pods?dryRun=All", "application/json", false},
		{http.MethodPatch, namespace + "/pods?dryRun=All", "application/json", false},
		{http.MethodGet, namespace, metadataObjectAccept, true},
		{http.MethodGet, namespace + "/pods?limit=256", metadataListAccept, true},
		{http.MethodGet, namespace + "/secrets?limit=256", "application/json", false},
		{http.MethodGet, "/api/v1/namespaces/kubescape/pods?limit=256", metadataListAccept, false},
	} {
		t.Run(trial.method+" "+trial.path+" "+trial.accept, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), trial.method, root+trial.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", trial.accept)
			req.Header.Set("Content-Type", "application/json")
			called := false
			peer := directAPIPeer{host: req.URL.Host, createScope: directCreateScope(kubescapeReplayScopePrefix + run),
				transport: transportFunc(func(*http.Request) (*http.Response, error) {
					called = true
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})}
			response, err := peer.RoundTrip(req)
			if response != nil {
				_ = response.Body.Close()
			}
			if called != trial.want || (err == nil) != trial.want {
				t.Fatalf("request reached peer=%t, want %t, error=%v", called, trial.want, err)
			}
		})
	}
}

func TestKubescapeResumeAdmissionBindsTheOriginalRun(t *testing.T) {
	const root = "https://203.0.113.10:6443"
	const originalRun = "71234567890"
	const namespace = "/api/v1/namespaces/" + KubescapeReplayNamespacePrefix + originalRun
	env := nativeSeedAdmissionDispatch()
	env["LONGHORN_V2_OPERATION"] = KubescapeResumeOperation
	env["LONGHORN_V2_CONFIRM"] = KubescapeResumeOperation + ":" + originalRun + ":" + strings.Repeat("a", 64)
	env["GITHUB_RUN_ID"] = "71234567891"
	env["KUBECONFIG"] = ""
	for _, trial := range []struct{ run, want string }{
		{originalRun, "fixed benchmark admission credentials and direct IPv4 peer are required"},
		{"71234567892", "protected Kubescape replay resume inventory is unverified"},
		{"", "protected Kubescape replay resume inventory is unverified"},
	} {
		_, _, err := LoadBenchmarkAdmissionClient(func(key string) string { return env[key] },
			netip.MustParseAddr("203.0.113.10"), trial.run)
		if err == nil || err.Error() != trial.want {
			t.Fatalf("resume admission error = %v, want %q", err, trial.want)
		}
	}
	peer := directAPIPeer{host: "203.0.113.10:6443", createScope: directCreateScope(kubescapeReplayScopePrefix + originalRun),
		transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}
	for _, trial := range []struct {
		method, path, accept string
		want                 bool
	}{
		{http.MethodGet, namespace + "/pods?limit=256", metadataListAccept, true},
		{http.MethodGet, namespace + "/secrets?limit=256", "application/json", false},
		{http.MethodGet, "/api/v1/namespaces/kubescape/pods?limit=256", metadataListAccept, false},
		{http.MethodPost, namespace + "/pods?dryRun=All", "application/json", true},
		{http.MethodPost, namespace + "/pods", "application/json", false},
	} {
		req, err := http.NewRequestWithContext(t.Context(), trial.method, root+trial.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", trial.accept)
		req.Header.Set("Content-Type", "application/json")
		res, err := peer.RoundTrip(req)
		if res != nil {
			_ = res.Body.Close()
		}
		if (err == nil) != trial.want {
			t.Fatalf("%s %s forwarded=%t, want=%t", trial.method, trial.path, err == nil, trial.want)
		}
	}
}
