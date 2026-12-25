package namespaceinventory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

// Binding is the identity of one observed object.
type Binding struct{ Name, Namespace, UID, Kind, Resource string }

// Inventory holds the observed bindings. They remain private until a caller
// explicitly copies them into its private journal. Default JSON serialization
// never publishes object identities. Accepted Kubescape scan records are kept
// apart by resource and name, since the storage omits some of their UIDs.
type Inventory struct {
	bindings    map[string]Binding
	scanRecords map[string]string
}

// Bindings returns a copy of the observed bindings ordered by UID.
func (i Inventory) Bindings() []Binding {
	result := make([]Binding, 0, len(i.bindings))
	for _, binding := range i.bindings {
		result = append(result, binding)
	}
	sort.Slice(result, func(a, b int) bool { return result[a].UID < result[b].UID })
	return result
}

type metadata struct {
	Name            string `json:"name"`
	Namespace       string `json:"namespace"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
	Continue        string `json:"continue"`
	Remaining       *int64 `json:"remainingItemCount"`
}
type partialObject struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   metadata `json:"metadata"`
}
type partialList struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   metadata        `json:"metadata"`
	Items      json.RawMessage `json:"items"`
}

func decode(raw []byte, target any, fields map[string][]string) error {
	if strictjson.Validate(raw, fields) != nil || json.Unmarshal(raw, target) != nil {
		return errors.New("namespace evidence is incomplete or ambiguous")
	}
	return nil
}

var metadataFields = map[string][]string{
	"":                 {"apiVersion", "kind", "metadata", "items"},
	"metadata":         {"name", "namespace", "uid", "resourceVersion", "continue", "remainingItemCount"},
	"items[]":          {"apiVersion", "kind", "metadata"},
	"items[].metadata": {"name", "namespace", "uid", "resourceVersion"},
}

func (r *reader) namespaceCurrent(ctx context.Context) error {
	raw, err := r.get(ctx, "/api/v1/namespaces/"+r.namespace, metadataObjectAccept)
	if err != nil {
		return err
	}
	var actual partialObject
	if decode(raw, &actual, metadataFields) != nil || actual.APIVersion != "meta.k8s.io/v1" || actual.Kind != "PartialObjectMetadata" || actual.Metadata.Name != r.namespace || actual.Metadata.Namespace != "" || actual.Metadata.UID != r.uid || actual.Metadata.ResourceVersion == "" {
		return errors.New("namespace identity is unverified or changed")
	}
	return nil
}

// Observe uses the caller's reviewed authenticated HTTP transport, fixed HTTPS
// API root and exact namespace UID. It never invokes a credential plugin or
// chooses a context. Bootstrap credential validation belongs to the caller.
func Observe(ctx context.Context, client *http.Client, endpoint *url.URL, namespace, uid string) (Inventory, error) {
	if !namespacePattern.MatchString(namespace) {
		return Inventory{}, errors.New("a receipted benchmark namespace is required")
	}
	return observeNamespace(ctx, client, endpoint, namespace, uid)
}

// ObserveEmailRecovery inventories one fresh Email recovery namespace. It also
// reads the scan records Kubescape's aggregated storage keeps there, accepting
// only the exact registration and record kinds in scan_records.go. A complete
// inventory alone never authorizes removing any resource.
func ObserveEmailRecovery(ctx context.Context, client *http.Client, endpoint *url.URL, namespace, uid string) (Inventory, error) {
	if !emailRecoveryPattern.MatchString(namespace) {
		return Inventory{}, errors.New("a fresh Email recovery namespace is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, namespace, uid, true)
}

const openBaoAuditRestoreNamespacePrefix = "openbao-audit-restore-"

// CorootPrometheusReplayNamespacePrefix identifies a run-owned Prometheus recovery namespace.
const CorootPrometheusReplayNamespacePrefix = "coroot-prometheus-replay-"

// ActualBudgetOffsiteReplayNamespacePrefix identifies a run-owned Actual Budget offsite recovery namespace.
const ActualBudgetOffsiteReplayNamespacePrefix = "actual-budget-offsite-recovery-"

// RustFSReplayNamespacePrefix identifies a run-owned RustFS recovery namespace.
const RustFSReplayNamespacePrefix = "lh-rustfs-replay-"

// KubescapeReplayNamespacePrefix identifies a run-owned Kubescape recovery namespace.
const KubescapeReplayNamespacePrefix = "lh-kubescape-replay-"

// HistoricalRootReplayNamespacePrefix identifies a run-owned historical snapshot recovery namespace.
const HistoricalRootReplayNamespacePrefix = "longhorn-root-restore-"

// ObserveOpenBaoAuditReplay reads every served namespaced kind and the exact
// derived Kubescape records for one isolated audit replay invocation.
func ObserveOpenBaoAuditReplay(ctx context.Context, client *http.Client, endpoint *url.URL, run, uid string) (Inventory, error) {
	if !runPattern.MatchString(run) {
		return Inventory{}, errors.New("an exact OpenBao audit replay invocation is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, openBaoAuditRestoreNamespacePrefix+run, uid, true)
}

// ObserveCorootPrometheusReplay inventories one workflow's isolated archive
// destination before retirement. The inventory includes Kubescape records.
func ObserveCorootPrometheusReplay(ctx context.Context, client *http.Client, endpoint *url.URL, run, uid string) (Inventory, error) {
	if !runPattern.MatchString(run) {
		return Inventory{}, errors.New("an exact Prometheus replay invocation is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, CorootPrometheusReplayNamespacePrefix+run, uid, true)
}

// ObserveActualBudgetOffsiteReplay inventories one isolated Actual Budget archive destination.
func ObserveActualBudgetOffsiteReplay(ctx context.Context, client *http.Client, endpoint *url.URL, run, uid string) (Inventory, error) {
	if !runPattern.MatchString(run) {
		return Inventory{}, errors.New("an exact Actual Budget offsite replay invocation is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, ActualBudgetOffsiteReplayNamespacePrefix+run, uid, true)
}

// ObserveRustFSReplay inventories one run-owned RustFS recovery namespace.
func ObserveRustFSReplay(ctx context.Context, client *http.Client, endpoint *url.URL, run, uid string) (Inventory, error) {
	if !runPattern.MatchString(run) {
		return Inventory{}, errors.New("an exact RustFS replay invocation is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, RustFSReplayNamespacePrefix+run, uid, true)
}

// ObserveKubescapeReplay inventories the exact isolated namespace before removal.
func ObserveKubescapeReplay(ctx context.Context, client *http.Client, endpoint *url.URL, run, uid string) (Inventory, error) {
	if !runPattern.MatchString(run) {
		return Inventory{}, errors.New("an exact Kubescape replay invocation is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, KubescapeReplayNamespacePrefix+run, uid, true)
}

// ObserveHistoricalRootReplay inventories one run-owned historical snapshot recovery namespace.
func ObserveHistoricalRootReplay(ctx context.Context, client *http.Client, endpoint *url.URL, run, uid string) (Inventory, error) {
	if !runPattern.MatchString(run) {
		return Inventory{}, errors.New("an exact historical snapshot restore invocation is required")
	}
	return observeNamespaceWith(ctx, client, endpoint, HistoricalRootReplayNamespacePrefix+run, uid, true)
}

func observeNamespace(ctx context.Context, client *http.Client, endpoint *url.URL, namespace, uid string) (Inventory, error) {
	return observeNamespaceWith(ctx, client, endpoint, namespace, uid, false)
}

func observeNamespaceWith(ctx context.Context, client *http.Client, endpoint *url.URL, namespace, uid string, scanRecords bool) (Inventory, error) {
	if endpoint == nil {
		return Inventory{}, errors.New("authenticated API root is required")
	}
	root := *endpoint
	kubescapeRun, kubescapeReplay := strings.CutPrefix(namespace, KubescapeReplayNamespacePrefix)
	auditRun, auditReplay := strings.CutPrefix(namespace, openBaoAuditRestoreNamespacePrefix)
	rustFSRun, rustFSReplay := strings.CutPrefix(namespace, RustFSReplayNamespacePrefix)
	prometheusRun, prometheusReplay := strings.CutPrefix(namespace, CorootPrometheusReplayNamespacePrefix)
	actualBudgetRun, actualBudgetReplay := strings.CutPrefix(namespace, ActualBudgetOffsiteReplayNamespacePrefix)
	historicalRun, historicalReplay := strings.CutPrefix(namespace, HistoricalRootReplayNamespacePrefix)
	recoveryNamespace := scanRecords && (emailRecoveryPattern.MatchString(namespace) ||
		kubescapeReplay && runPattern.MatchString(kubescapeRun) ||
		auditReplay && runPattern.MatchString(auditRun) || rustFSReplay && runPattern.MatchString(rustFSRun) ||
		prometheusReplay && runPattern.MatchString(prometheusRun) || actualBudgetReplay && runPattern.MatchString(actualBudgetRun) ||
		historicalReplay && runPattern.MatchString(historicalRun))
	if client == nil || root.Scheme != "https" || root.Host == "" || root.Opaque != "" || root.ForceQuery || root.User != nil || root.RawQuery != "" || root.Fragment != "" || (root.Path != "" && root.Path != "/") || (!namespacePattern.MatchString(namespace) && !recoveryNamespace) || len(namespace) > 63 || uid == "" || len(uid) > 128 {
		return Inventory{}, errors.New("fixed benchmark namespace and authenticated API root are required")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := observationActive(ctx); err != nil {
		return Inventory{}, err
	}
	r := reader{client: *client, endpoint: &root, namespace: namespace, uid: uid, scanRecords: scanRecords}
	r.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if r.client.Timeout == 0 || r.client.Timeout > 20*time.Second {
		r.client.Timeout = 20 * time.Second
	}
	if err := r.namespaceCurrent(ctx); err != nil {
		return Inventory{}, err
	}
	resources, err := r.discovery(ctx)
	if err != nil {
		return Inventory{}, err
	}
	coverage, err := r.nativeCoverage(ctx, resources)
	if err != nil {
		return Inventory{}, err
	}
	result := Inventory{bindings: map[string]Binding{}, scanRecords: map[string]string{}}
	for _, resource := range resources.resources {
		raw, err := r.get(ctx, resource.prefix+"/namespaces/"+namespace+"/"+resource.name, metadataListAccept)
		if err != nil {
			return Inventory{}, err
		}
		// Kubescape's storage sets no list resourceVersion; a continuation or
		// remainder still marks its collection as partial.
		records := r.scanRecords && resource.prefix == "/apis/"+scanGroupVersion
		var actual partialList
		if decode(raw, &actual, metadataFields) != nil || actual.APIVersion != "meta.k8s.io/v1" || actual.Kind != "PartialObjectMetadataList" || (actual.Metadata.ResourceVersion == "" && !records) || actual.Metadata.Continue != "" || actual.Metadata.Remaining != nil && *actual.Metadata.Remaining != 0 || actual.Items == nil {
			return Inventory{}, errors.New("namespace collection is partial or not metadata-only")
		}
		// The native metadata converter leaves Items nil for a complete empty
		// list, serialized as null. Missing items is still incomplete evidence.
		var items []partialObject
		if json.Unmarshal(actual.Items, &items) != nil {
			return Inventory{}, errors.New("namespace collection items are malformed")
		}
		if records {
			if err := scanRecordList(resource, namespace, items, result.scanRecords); err != nil {
				return Inventory{}, err
			}
			continue
		}
		seenItems := map[string]bool{}
		for _, item := range items {
			m := item.Metadata
			if item.APIVersion != "meta.k8s.io/v1" || item.Kind != "PartialObjectMetadata" || m.Namespace != namespace || m.UID == "" || len(m.UID) > 128 || m.ResourceVersion == "" || len(m.Name) > 253 || !namePattern.MatchString(m.Name) || seenItems[m.UID] {
				return Inventory{}, errors.New("namespace child identity is incomplete")
			}
			seenItems[m.UID] = true
			group := ""
			if strings.HasPrefix(resource.prefix, "/apis/") {
				group = strings.Split(strings.TrimPrefix(resource.prefix, "/apis/"), "/")[0]
			}
			groupResource := resource.name
			if group != "" {
				groupResource += "." + group
			}
			binding := Binding{m.Name, m.Namespace, m.UID, resource.kind, groupResource}
			if old, exists := result.bindings[m.UID]; exists && old != binding {
				if !eventAlias(old, binding) {
					return Inventory{}, errors.New("namespace child UID has conflicting identities")
				}
				// The same Event is served by both Event APIs; keep its first identity.
				continue
			}
			result.bindings[m.UID] = binding
		}
	}
	if err := scanRecordsComplete(result.scanRecords); err != nil {
		return Inventory{}, err
	}
	checked, err := r.discovery(ctx)
	if err != nil || !reflect.DeepEqual(checked, resources) {
		return Inventory{}, errors.New("served namespace resources changed during inventory")
	}
	checkedCoverage, err := r.nativeCoverage(ctx, checked)
	if err != nil || !reflect.DeepEqual(checkedCoverage, coverage) {
		return Inventory{}, errors.New("APIService deletion coverage changed during inventory")
	}
	if err := r.namespaceCurrent(ctx); err != nil {
		return Inventory{}, err
	}
	if observationActive(ctx) != nil {
		return Inventory{}, errors.New("namespace inventory expired")
	}
	return result, nil
}

// eventAlias reports whether two bindings are one Event read through its two
// served APIs, core v1 and events.k8s.io, which share one stored object and UID.
// Any other difference in identity is still a conflict.
func eventAlias(a, b Binding) bool {
	resources := map[string]bool{a.Resource: true, b.Resource: true}
	return a.Kind == "Event" && b.Kind == "Event" && a.Name == b.Name && a.Namespace == b.Namespace &&
		a.UID == b.UID && len(resources) == 2 && resources["events"] && resources["events.events.k8s.io"]
}
