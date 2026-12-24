package namespaceinventory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testNamespace = "longhorn-benchmark-v1-1234"

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A deadline may pass before its cancellation notification is delivered.
type unsignalledDeadline struct {
	context.Context
	expires *atomic.Int64
}

func (c unsignalledDeadline) Deadline() (time.Time, bool) {
	return time.Unix(0, c.expires.Load()), true
}

func TestOpaqueRootAndUnsignalledExpiredContextCannotStartRequests(t *testing.T) {
	for _, failure := range []string{"opaque root", "expired context"} {
		t.Run(failure, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected request") })}
			endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
			ctx := context.Background()
			if failure == "opaque root" {
				endpoint.Opaque = "//other.invalid/arbitrary"
			} else {
				expires := &atomic.Int64{}
				expires.Store(time.Now().Add(-time.Second).UnixNano())
				ctx = unsignalledDeadline{context.Background(), expires}
			}
			result, err := Observe(ctx, client, endpoint, testNamespace, "namespace-uid")
			if err == nil || calls != 0 || len(result.Bindings()) != 0 {
				t.Fatalf("invalid boundary started requests: count=%d error=%v", calls, err)
			}
		})
	}
}

func TestObserveUsesEveryServedVersionAndMetadataOnly(t *testing.T) {
	result, err := observeFixture(t, "")
	if err != nil || len(result.Bindings()) != 2 {
		t.Fatalf("complete metadata inventory failed: count=%d error=%v", len(result.Bindings()), err)
	}
	for _, binding := range result.Bindings() {
		if binding.Resource != map[string]string{"Widget": "widgets.example.io", "Secret": "secrets"}[binding.Kind] {
			t.Fatal("group/resource identity was discarded or versioned")
		}
	}
}

func TestNativeEmptyMetadataListMayContainNullItems(t *testing.T) {
	result, err := observeFixture(t, "native empty list")
	if err != nil || len(result.Bindings()) != 0 {
		t.Fatalf("native complete empty list was refused: %v", err)
	}
}

func TestInventoryRejectsTheLonghornSystemNamespace(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an out-of-scope namespace started an API request")
		return nil, errors.New("outside the reviewed namespaces")
	})}
	endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
	if _, err := observeNamespace(t.Context(), client, endpoint, "longhorn-system", "namespace-uid"); err == nil {
		t.Fatal("the Longhorn system namespace was accepted")
	}
}

const testEmailNamespace = "email-data-recovery-45123456789"
const testAuditRun = "71234567890"
const testAuditNamespace = openBaoAuditRestoreNamespacePrefix + testAuditRun
const testKubescapeReplayNamespace = KubescapeReplayNamespacePrefix + testAuditRun
const testRustFSReplayNamespace = RustFSReplayNamespacePrefix + testAuditRun
const testPrometheusReplayNamespace = CorootPrometheusReplayNamespacePrefix + testAuditRun
const testHistoricalRootReplayNamespace = HistoricalRootReplayNamespacePrefix + testAuditRun

func TestAuditReplayInventoryEnforcesItsOwnNamespaceAndNativeCoverage(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "scan records", testAuditNamespace)
	if err != nil || len(result.Bindings()) != 2 || len(result.scanRecords) != 3 {
		t.Fatalf("the exact audit namespace inventory is incomplete: %v", err)
	}
	for _, failure := range []string{"namespace replaced", "full Secret response", "remote deletable API", "scan records from another service"} {
		result, err := observeFixtureInNamespace(t, failure, testAuditNamespace)
		if err == nil || len(result.Bindings()) != 0 {
			t.Fatalf("an incomplete audit namespace inventory was admitted: %s", failure)
		}
	}
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an out-of-scope namespace started an API request")
		return nil, errors.New("outside the audit replay invocation")
	})}
	endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
	for _, run := range []string{"", "01234567890", "../production", testEmailNamespace, testAuditNamespace} {
		if _, err := ObserveOpenBaoAuditReplay(t.Context(), client, endpoint, run, "uid"); err == nil {
			t.Fatal("a foreign audit replay invocation was accepted")
		}
	}
}

func TestRustFSReplayInventoryRequiresItsOwnNamespaceAndCompleteReads(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "scan records", testRustFSReplayNamespace)
	if err != nil || len(result.Bindings()) != 2 || len(result.scanRecords) != 3 {
		t.Fatalf("the exact RustFS replay namespace inventory is incomplete: %v", err)
	}
	for _, failure := range []string{"namespace replaced", "full Secret response", "remote deletable API", "scan records from another service"} {
		result, err := observeFixtureInNamespace(t, failure, testRustFSReplayNamespace)
		if err == nil || len(result.Bindings()) != 0 {
			t.Fatalf("an incomplete RustFS namespace inventory was admitted: %s", failure)
		}
	}
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an out-of-scope RustFS namespace started an API request")
		return nil, errors.New("outside the RustFS replay invocation")
	})}
	endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
	for _, run := range []string{"", "01234567890", "../production", testEmailNamespace, testAuditNamespace, testRustFSReplayNamespace} {
		if _, err := ObserveRustFSReplay(t.Context(), client, endpoint, run, "uid"); err == nil {
			t.Fatal("a foreign RustFS replay invocation was accepted")
		}
	}
}

func TestPrometheusReplayInventoryRequiresItsOwnNamespaceAndCompleteReads(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "scan records", testPrometheusReplayNamespace)
	if err != nil || len(result.Bindings()) != 2 || len(result.scanRecords) != 3 {
		t.Fatalf("the exact Prometheus replay namespace inventory is incomplete: %v", err)
	}
	for _, failure := range []string{"namespace replaced", "full Secret response", "remote deletable API", "scan records from another service"} {
		result, err := observeFixtureInNamespace(t, failure, testPrometheusReplayNamespace)
		if err == nil || len(result.Bindings()) != 0 {
			t.Fatalf("an incomplete Prometheus namespace inventory was admitted: %s", failure)
		}
	}
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an out-of-scope Prometheus namespace started an API request")
		return nil, errors.New("outside the Prometheus replay invocation")
	})}
	endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
	for _, run := range []string{"", "01234567890", "../production", testRustFSReplayNamespace, testPrometheusReplayNamespace} {
		if _, err := ObserveCorootPrometheusReplay(t.Context(), client, endpoint, run, "uid"); err == nil {
			t.Fatal("a foreign Prometheus replay invocation was accepted")
		}
	}
}

func TestKubescapeReplayInventoryUsesOnlyItsExactNamespace(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "scan records", testKubescapeReplayNamespace)
	if err != nil || len(result.Bindings()) != 2 || len(result.scanRecords) != 3 {
		t.Fatalf("the exact Kubescape namespace inventory is incomplete: %v", err)
	}
	for _, failure := range []string{"namespace replaced", "full Secret response", "scan records from another service"} {
		result, err := observeFixtureInNamespace(t, failure, testKubescapeReplayNamespace)
		if err == nil || len(result.Bindings()) != 0 {
			t.Fatalf("an incomplete Kubescape inventory was admitted: %s", failure)
		}
	}
}

func TestHistoricalRootReplayInventoryRequiresItsOwnNamespaceAndCompleteReads(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "scan records", testHistoricalRootReplayNamespace)
	if err != nil || len(result.Bindings()) != 2 || len(result.scanRecords) != 3 {
		t.Fatalf("the exact historical restore namespace inventory is incomplete: %v", err)
	}
	for _, failure := range []string{"namespace replaced", "full Secret response", "remote deletable API", "scan records from another service"} {
		result, err := observeFixtureInNamespace(t, failure, testHistoricalRootReplayNamespace)
		if err == nil || len(result.Bindings()) != 0 {
			t.Fatalf("an incomplete historical restore namespace inventory was admitted: %s", failure)
		}
	}
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an out-of-scope historical restore namespace started an API request")
		return nil, errors.New("outside the historical restore invocation")
	})}
	endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
	for _, run := range []string{"", "01234567890", "../production", testPrometheusReplayNamespace, testHistoricalRootReplayNamespace} {
		if _, err := ObserveHistoricalRootReplay(t.Context(), client, endpoint, run, "uid"); err == nil {
			t.Fatal("a foreign historical restore invocation was accepted")
		}
	}
}

func TestEmailInventoryCoversAllServedKinds(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "", testEmailNamespace)
	if err != nil || len(result.Bindings()) != 2 {
		t.Fatalf("Email inventory failed: %v", err)
	}
	for _, failure := range []string{"continued list", "changed discovery", "namespace replaced", "full Secret response", "duplicate UID", "remote deletable API"} {
		result, err = observeFixtureInNamespace(t, failure, testEmailNamespace)
		if err == nil || len(result.Bindings()) != 0 {
			t.Fatalf("incomplete Email inventory accepted: %s", failure)
		}
	}
	requests := 0
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected request")
	})}
	endpoint := &url.URL{Scheme: "https", Host: "reviewed.invalid"}
	for _, namespace := range []string{"email-data-recovery-123456", "email-data-recovery-0123456789", "email-data-recovery-1234567x", "longhorn-system", testNamespace} {
		if result, err = ObserveEmailRecovery(context.Background(), client, endpoint, namespace, "uid"); err == nil || requests != 0 || len(result.Bindings()) != 0 {
			t.Fatalf("a namespace outside the Email recovery grammar was admitted: %s", namespace)
		}
	}
	if namespacePattern.MatchString(testEmailNamespace) {
		t.Fatal("Email recovery namespace overlaps the benchmark namespace grammar")
	}
	if result, err = Observe(context.Background(), client, endpoint, testEmailNamespace, "uid"); err == nil || requests != 0 || len(result.Bindings()) != 0 {
		t.Fatal("Email namespace admitted by the benchmark API")
	}
}

// Kubescape's storage is a remote API backend. Only an Email recovery
// inventory accepts its exact registration and record kinds; its profile
// records carry no UID and its computed views no version.
func TestEmailInventoryAcceptsOnlyKubescapeScanRecords(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "scan records", testEmailNamespace)
	if err != nil || len(result.Bindings()) != 2 || len(result.scanRecords) != 3 {
		t.Fatalf("Kubescape scan records prevented a complete Email inventory: bindings=%d records=%d error=%v", len(result.Bindings()), len(result.scanRecords), err)
	}
	for _, failure := range []string{"scan records from another service", "scan records under another version", "scan missing service", "scan local registration", "scan image record", "scan record of a mislabelled kind", "scan continued list", "scan foreign namespace", "scan record without version", "scan duplicate record", "scan view without source"} {
		t.Run(failure, func(t *testing.T) {
			result, err := observeFixtureInNamespace(t, failure, testEmailNamespace)
			if err == nil || len(result.Bindings()) != 0 || len(result.scanRecords) != 0 {
				t.Fatal("an unaccepted scan record or registration was admitted")
			}
		})
	}
	if result, err = observeFixture(t, "scan records"); err == nil || len(result.Bindings()) != 0 {
		t.Fatal("the benchmark inventory admitted a remote API backend")
	}
}

// productionCollections makes one fixture inventory need about 614 reads,
// above the 576 production needed on 2026-11-25 (see requestLimit).
const productionCollections = 600

func TestInventoryCompletesOnAProductionSizedAPI(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "production-sized discovery", testEmailNamespace)
	if err != nil || len(result.Bindings()) != 2 {
		t.Fatalf("a production-sized API exceeded the inventory bounds: %v", err)
	}
}

// One stored Event is served by core v1 and events.k8s.io under the same UID.
// That alias is one object; any other identity difference stays a conflict.
func TestEventAliasesAreOneObject(t *testing.T) {
	result, err := observeFixtureInNamespace(t, "event alias", testEmailNamespace)
	if err != nil {
		t.Fatalf("Event aliases were read as conflicting identities: %v", err)
	}
	events := 0
	for _, binding := range result.Bindings() {
		if binding.Kind == "Event" {
			events++
		}
	}
	if len(result.Bindings()) != 3 || events != 1 {
		t.Fatalf("want secret, widget and one Event, got %d bindings with %d Events", len(result.Bindings()), events)
	}
	if result, err = observeFixtureInNamespace(t, "event alias renamed", testEmailNamespace); err == nil || len(result.Bindings()) != 0 {
		t.Fatal("two different Events with one UID were accepted")
	}
}

func TestIncompleteOrUnboundObservationDiscardsEverything(t *testing.T) {
	for _, failure := range []string{"discovery failed", "changed discovery", "another core version", "another core resource version", "unversioned group resources", "wrong group version", "missing namespace scope", "missing list verb", "remote deletable API", "partial APIService roster", "changed APIService roster", "full Secret response", "missing items", "continued list", "unknown remainder", "duplicate UID", "duplicate UID different kind", "duplicate identical item", "namespace replaced", "deadline on final read", "redirect", "oversized", "duplicate field"} {
		t.Run(failure, func(t *testing.T) {
			result, err := observeFixture(t, failure)
			if err == nil || len(result.Bindings()) != 0 {
				t.Fatal("partial or unbound inventory was retained")
			}
		})
	}
}

func observeFixture(t *testing.T, failure string) (Inventory, error) {
	return observeFixtureInNamespace(t, failure, testNamespace)
}

func observeFixtureInNamespace(t *testing.T, failure, namespace string) (Inventory, error) {
	t.Helper()
	testNamespace := namespace
	discoveries, namespaces := 0, 0
	expires := &atomic.Int64{}
	expires.Store(time.Now().Add(time.Minute).UnixNano())
	seen := map[string]int{}
	scanFixture, scanVersion := strings.HasPrefix(failure, "scan"), "v1beta1"
	if failure == "scan records under another version" {
		scanVersion = "v1beta2"
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respond := func(body string) {
			if _, err := fmt.Fprint(w, body); err != nil && failure == "" {
				t.Errorf("fixture response failed: %v", err)
			}
		}
		if r.Method != "GET" || r.ContentLength > 0 {
			t.Error("inventory attempted a non-read request")
			w.WriteHeader(500)
			return
		}
		seen[r.URL.Path]++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/apis/apiregistration.k8s.io/v1/apiservices" {
			continuation, rv := "", "10"
			if failure == "partial APIService roster" {
				continuation = "next"
			}
			if failure == "changed APIService roster" && seen[r.URL.Path] > 1 {
				rv = "11"
			}
			service := ""
			if failure == "remote deletable API" {
				service = `,"service":{"name":"remote","namespace":"system"}`
			}
			scan := ""
			if scanFixture && failure != "scan missing service" {
				scanService := `,"service":{"name":"storage","namespace":"kubescape"}`
				switch failure {
				case "scan records from another service":
					scanService = `,"service":{"name":"other","namespace":"kubescape"}`
				case "scan local registration":
					scanService = ""
				}
				scan = fmt.Sprintf(`,{"metadata":{"name":"%s.spdx.softwarecomposition.kubescape.io","uid":"scan-service","resourceVersion":"3"},"spec":{"group":"spdx.softwarecomposition.kubescape.io","version":%q%s}}`, scanVersion, scanVersion, scanService)
			}
			respond(fmt.Sprintf(`{"apiVersion":"apiregistration.k8s.io/v1","kind":"APIServiceList","metadata":{"resourceVersion":"1","continue":%q},"items":[{"metadata":{"name":"v1.example.io","uid":"api-service","resourceVersion":%q},"spec":{"group":"example.io","version":"v1"%s}}%s]}`, continuation, rv, service, scan))
			return
		}
		scanPrefix := "/apis/spdx.softwarecomposition.kubescape.io/" + scanVersion
		if scanFixture && r.URL.Path == scanPrefix {
			profileKind := "ContainerProfile"
			if failure == "scan record of a mislabelled kind" {
				profileKind = "SBOMSyft"
			}
			respond(fmt.Sprintf(`{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"spdx.softwarecomposition.kubescape.io/%s","resources":[{"name":"containerprofiles","kind":%q,"namespaced":true,"verbs":["get","list","delete"]},{"name":"networkneighborhoods","kind":"NetworkNeighborhood","namespaced":true,"verbs":["get","list","delete"]},{"name":"generatednetworkpolicies","kind":"GeneratedNetworkPolicy","namespaced":true,"verbs":["get","list","delete"]},{"name":"sbomsyfts","kind":"SBOMSyft","namespaced":true,"verbs":["get","list","delete"]}]}`, scanVersion, profileKind))
			return
		}
		if scanFixture && strings.HasPrefix(r.URL.Path, scanPrefix+"/namespaces/"+testNamespace+"/") {
			if r.Header.Get("Accept") != metadataListAccept || r.URL.RawQuery != "limit=256" {
				t.Error("scan record read was not fixed, complete and metadata-only")
			}
			// Hand-checked shapes from the production storage: no list version,
			// no UID on profile records, neither UID nor version on a computed view.
			resource := strings.TrimPrefix(r.URL.Path, scanPrefix+"/namespaces/"+testNamespace+"/")
			item := func(name, namespace, version string) string {
				if version != "" {
					version = fmt.Sprintf(`,"resourceVersion":%q`, version)
				}
				return fmt.Sprintf(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"name":%q,"namespace":%q%s,"labels":{"kubescape.io/workload-name":"reader"}}}`, name, namespace, version)
			}
			listMetadata, items := "{}", []string{}
			switch resource {
			case "containerprofiles":
				namespace, version := testNamespace, "5"
				if failure == "scan foreign namespace" {
					namespace = "another"
				}
				if failure == "scan record without version" {
					version = ""
				}
				items = append(items, item("pod-reader-reader", namespace, version))
				if failure == "scan duplicate record" {
					items = append(items, item("pod-reader-reader", namespace, version))
				}
				if failure == "scan continued list" {
					listMetadata = `{"continue":"2165703"}`
				}
			case "networkneighborhoods":
				items = append(items, item("pod-reader", testNamespace, "6"))
			case "generatednetworkpolicies":
				name := "pod-reader"
				if failure == "scan view without source" {
					name = "pod-other"
				}
				items = append(items, item(name, testNamespace, ""))
			case "sbomsyfts":
				if failure == "scan image record" {
					items = append(items, item("image-digest", testNamespace, "7"))
				}
			default:
				t.Errorf("unapproved scan record target: %s", r.URL.Path)
			}
			respond(fmt.Sprintf(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":%s,"items":[%s]}`, listMetadata, strings.Join(items, ",")))
			return
		}
		if r.URL.Path == "/api/v1/namespaces/"+testNamespace {
			namespaces++
			if failure == "deadline on final read" && namespaces > 1 {
				expires.Store(time.Now().Add(-time.Second).UnixNano())
			}
			if r.Header.Get("Accept") != metadataObjectAccept {
				t.Error("Namespace was fetched without metadata-only negotiation")
			}
			uid := "namespace-uid"
			if failure == "namespace replaced" && namespaces > 1 {
				uid = "replacement"
			}
			respond(fmt.Sprintf(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"name":%q,"uid":%q,"resourceVersion":"7"}}`, testNamespace, uid))
			return
		}
		if r.URL.Path == "/api" {
			discoveries++
			if failure == "discovery failed" {
				w.WriteHeader(503)
				return
			}
			// The production API's answer to /api, and to /api/v1 below, states no
			// apiVersion; every other discovery answer does.
			stated := ""
			if failure == "another core version" {
				stated = `"apiVersion":"v2",`
			}
			respond(`{` + stated + `"kind":"APIVersions","versions":["v1"],"serverAddressByClientCIDRs":[{"clientCIDR":"0.0.0.0/0","serverAddress":"192.0.2.1:6443"}]}`)
			return
		}
		if r.URL.Path == "/apis" {
			if failure == "changed discovery" && discoveries > 1 {
				respond(`{"apiVersion":"v1","kind":"APIGroupList","groups":[]}`)
				return
			}
			events := ""
			if strings.HasPrefix(failure, "event alias") {
				events = `,{"name":"events.k8s.io","versions":[{"groupVersion":"events.k8s.io/v1","version":"v1"}]}`
			}
			if scanFixture {
				events += fmt.Sprintf(`,{"name":"spdx.softwarecomposition.kubescape.io","versions":[{"groupVersion":"spdx.softwarecomposition.kubescape.io/%s","version":%q}]}`, scanVersion, scanVersion)
			}
			respond(`{"apiVersion":"v1","kind":"APIGroupList","groups":[{"name":"example.io","versions":[{"groupVersion":"example.io/v1","version":"v1"},{"groupVersion":"example.io/v2","version":"v2"}]}` + events + `]}`)
			return
		}
		gv := ""
		switch r.URL.Path {
		case "/api/v1":
			gv = "v1"
		case "/apis/example.io/v1":
			gv = "example.io/v1"
		case "/apis/example.io/v2":
			gv = "example.io/v2"
		case "/apis/events.k8s.io/v1":
			gv = "events.k8s.io/v1"
		}
		if gv != "" {
			if failure == "wrong group version" {
				gv = "wrong/v1"
			}
			resource, kind := "secrets", "Secret"
			if strings.HasPrefix(gv, "example.io/") {
				resource, kind = "widgets", "Widget"
			}
			if gv == "events.k8s.io/v1" {
				resource, kind = "events", "Event"
			}
			verbs := `["get","list","delete"]`
			if failure == "missing list verb" {
				verbs = `["get","delete"]`
			}
			stated := `"apiVersion":"v1",`
			switch {
			case failure == "another core resource version" && gv == "v1":
				stated = `"apiVersion":"v2",`
			case gv == "v1" || failure == "unversioned group resources":
				stated = ""
			}
			body := fmt.Sprintf(`{%s"kind":"APIResourceList","groupVersion":%q,"resources":[{"name":%q,"kind":%q,"namespaced":true,"verbs":%s},{"name":"widgets/status","kind":"Widget","namespaced":true,"verbs":["get","update"]}]}`, stated, gv, resource, kind, verbs)
			if failure == "missing namespace scope" {
				body = strings.Replace(body, `"namespaced":true,`, "", 1)
			}
			if strings.HasPrefix(failure, "event alias") && gv == "v1" {
				body = strings.Replace(body, `"resources":[`, `"resources":[{"name":"events","kind":"Event","namespaced":true,"verbs":["get","list","delete"]},`, 1)
			}
			if failure == "production-sized discovery" && gv == "v1" {
				var many strings.Builder
				for index := range productionCollections {
					fmt.Fprintf(&many, `{"name":"things%d","kind":"Thing%d","namespaced":true,"verbs":["get","list","delete"]},`, index, index)
				}
				body = strings.Replace(body, `"resources":[`, `"resources":[`+many.String(), 1)
			}
			respond(body)
			return
		}
		if strings.Contains(r.URL.Path, "/namespaces/"+testNamespace+"/") {
			if r.Header.Get("Accept") != metadataListAccept || r.URL.RawQuery != "limit=256" {
				t.Error("collection read was not fixed, complete and metadata-only")
			}
			if failure == "redirect" {
				http.Redirect(w, r, "/unapproved", http.StatusFound)
				return
			}
			if failure == "oversized" {
				respond(strings.Repeat("x", 2*1024*1024))
				return
			}
			if failure == "full Secret response" {
				respond(`{"apiVersion":"v1","kind":"SecretList","metadata":{"resourceVersion":"8"},"items":[]}`)
				return
			}
			if failure == "native empty list" || (failure == "production-sized discovery" && strings.Contains(r.URL.Path, "/things")) {
				respond(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{"resourceVersion":"8"},"items":null}`)
				return
			}
			if failure == "missing items" {
				respond(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{"resourceVersion":"8"}}`)
				return
			}
			name, uid := "widget", "widget-uid"
			if strings.HasSuffix(r.URL.Path, "/secrets") {
				name, uid = "token", "secret-uid"
			}
			if failure == "duplicate UID different kind" {
				name, uid = "same-name", "same-uid"
			}
			if strings.HasSuffix(r.URL.Path, "/events") {
				name, uid = "reader.1", "event-uid"
				if failure == "event alias renamed" && strings.HasPrefix(r.URL.Path, "/apis/") {
					name = "other.1"
				}
			}
			if failure == "duplicate UID" && strings.HasSuffix(r.URL.Path, "/v2/namespaces/"+testNamespace+"/widgets") {
				name = "different-widget"
			}
			continuation, remainder := "", ""
			if failure == "continued list" {
				continuation = "next"
			}
			if failure == "unknown remainder" {
				remainder = `,"remainingItemCount":1`
			}
			body := fmt.Sprintf(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{"resourceVersion":"8","continue":%q%s},"items":[{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"name":%q,"namespace":%q,"uid":%q,"resourceVersion":"9"}}]}`, continuation, remainder, name, testNamespace, uid)
			if failure == "duplicate field" {
				body = strings.Replace(body, `"uid":`, `"uid":"foreign","uid":`, 1)
			}
			if failure == "duplicate identical item" {
				prefix, items, _ := strings.Cut(body, `"items":[`)
				item := strings.TrimSuffix(items, "]}")
				body = prefix + `"items":[` + item + "," + item + "]}"
			}
			respond(body)
			return
		}
		t.Errorf("unapproved request target: %s", r.URL.Path)
		w.WriteHeader(500)
	}))
	t.Cleanup(server.Close)
	endpoint, _ := url.Parse(server.URL)
	ctx := context.Context(context.Background())
	if failure == "deadline on final read" {
		ctx = unsignalledDeadline{context.Background(), expires}
	}
	var result Inventory
	var err error
	switch namespace {
	case testEmailNamespace:
		result, err = ObserveEmailRecovery(ctx, server.Client(), endpoint, namespace, "namespace-uid")
	case testAuditNamespace:
		result, err = ObserveOpenBaoAuditReplay(ctx, server.Client(), endpoint, testAuditRun, "namespace-uid")
	case testKubescapeReplayNamespace:
		client := *server.Client()
		client.Transport = directAPIPeer{host: endpoint.Host, transport: client.Transport,
			createScope: directCreateScope(kubescapeReplayScopePrefix + testAuditRun)}
		result, err = ObserveKubescapeReplay(ctx, &client, endpoint, testAuditRun, "namespace-uid")
	case testRustFSReplayNamespace:
		client := *server.Client()
		client.Transport = directAPIPeer{host: endpoint.Host, transport: client.Transport,
			createScope: directCreateScope(rustFSReplayRecoveryScopePrefix + testAuditRun)}
		result, err = ObserveRustFSReplay(ctx, &client, endpoint, testAuditRun, "namespace-uid")
	case testPrometheusReplayNamespace:
		client := *server.Client()
		client.Transport = directAPIPeer{host: endpoint.Host, transport: client.Transport,
			createScope: directCreateScope(corootPrometheusRecoveryScopePrefix + testAuditRun)}
		result, err = ObserveCorootPrometheusReplay(ctx, &client, endpoint, testAuditRun, "namespace-uid")
	case testHistoricalRootReplayNamespace:
		client := *server.Client()
		client.Transport = directAPIPeer{host: endpoint.Host, transport: client.Transport,
			createScope: directCreateScope(historicalRootReplayScopePrefix + testAuditRun)}
		result, err = ObserveHistoricalRootReplay(ctx, &client, endpoint, testAuditRun, "namespace-uid")
	default:
		result, err = Observe(ctx, server.Client(), endpoint, testNamespace, "namespace-uid")
	}
	server.Close()
	if failure == "" && (seen["/apis/example.io/v1/namespaces/"+testNamespace+"/widgets"] != 1 || seen["/apis/example.io/v2/namespaces/"+testNamespace+"/widgets"] != 1) {
		t.Error("a served version was omitted")
	}
	return result, err
}
