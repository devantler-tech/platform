package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
)

const (
	primaryName = database + "-1"
	waitingName = database + "-2"
	podsPath    = "/api/v1/namespaces/" + namespace + "/pods"
	primaryPath = podsPath + "/" + primaryName
	waitingPath = podsPath + "/" + waitingName
)

const stuckState = `
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: cloudnative-pg, namespace: cnpg-system},
   spec: {template: {spec: {containers: [{name: manager, image: "ghcr.io/cloudnative-pg/cloudnative-pg:1.31.0"}]}}}, status: {readyReplicas: 2}}
- {apiVersion: postgresql.cnpg.io/v1, kind: Cluster, metadata: {name: business-site-portal-db, namespace: business-site, uid: cluster-uid},
   status: {currentPrimary: business-site-portal-db-1, targetPrimary: business-site-portal-db-1, danglingPVC: [business-site-portal-db-1]}}
- {apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: business-site-portal-db-1, namespace: business-site, uid: claim-uid,
     labels: {cnpg.io/cluster: business-site-portal-db, cnpg.io/instanceName: business-site-portal-db-1, cnpg.io/instanceRole: primary},
     ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: business-site-portal-db, uid: cluster-uid, controller: true}],
     annotations: {cnpg.io/pvcStatus: ready}}, spec: {volumeName: volume-1}, status: {phase: Bound}}
- {apiVersion: v1, kind: PersistentVolume, metadata: {name: volume-1, uid: volume-uid}, spec: {claimRef: {uid: claim-uid}}, status: {phase: Bound}}
- {apiVersion: v1, kind: Pod, metadata: {name: business-site-portal-db-2, namespace: business-site, uid: waiting-uid,
     labels: {cnpg.io/cluster: business-site-portal-db, cnpg.io/podRole: instance},
     ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: business-site-portal-db, uid: cluster-uid, controller: true}]},
   spec: {nodeName: server-b}, status: {phase: Pending, initContainerStatuses: [
     {name: bootstrap-controller, state: {terminated: {exitCode: 0}}}, {name: bootstrap-instance, state: {running: {}}}]}}
- {apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: business-site-portal-db-2, namespace: business-site, uid: waiting-claim-uid,
     labels: {cnpg.io/cluster: business-site-portal-db, cnpg.io/instanceName: business-site-portal-db-2, cnpg.io/instanceRole: replica},
     annotations: {cnpg.io/pvcStatus: initializing}}, spec: {volumeName: volume-2}, status: {phase: Bound}}
`

const (
	operatorIndex = iota
	clusterIndex
	claimIndex
	volumeIndex
	waitingIndex
	waitingClaimIndex
)

func primaryPod(ready string) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": primaryName, "namespace": namespace, "uid": "primary-uid"},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
	}
}

func set(t *testing.T, object map[string]any, value any, path ...string) {
	t.Helper()
	if err := unstructured.SetNestedField(object, value, path...); err != nil {
		t.Fatal(err)
	}
}

// setCopy replaces the state of the waiting member's first copy.
func setCopy(t *testing.T, objects []map[string]any, state map[string]any) {
	t.Helper()
	if err := unstructured.SetNestedSlice(objects[waitingIndex], []any{state}, "status", "initContainerStatuses"); err != nil {
		t.Fatal(err)
	}
}

// fakeAPI serves the fixture objects and records every request that is not a read.
type fakeAPI struct {
	mu      sync.Mutex
	objects map[string]map[string]any
	reads   map[string]int
	writes  []string
	// intercept may change the objects or return a status to fail a request with.
	intercept func(a *fakeAPI, method, path string) int
}

func (a *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	if r.Method == http.MethodGet {
		a.reads[path]++
	} else {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		a.writes = append(a.writes, r.Method+" "+path+" "+strings.TrimSpace(body.String()))
	}
	if a.intercept != nil {
		if status := a.intercept(a, r.Method, path); status != 0 {
			reply(w, status, metav1.Status{Status: "Failure", Reason: metav1.StatusReasonForbidden})
			return
		}
	}
	if r.Method == http.MethodGet && path == podsPath {
		if r.URL.Query().Get("labelSelector") != "cnpg.io/cluster="+database+",cnpg.io/podRole=instance" {
			reply(w, http.StatusBadRequest, metav1.Status{Status: "Failure"})
			return
		}
		members := []map[string]any{}
		for key, object := range a.objects {
			if strings.HasPrefix(key, podsPath+"/") {
				members = append(members, object)
			}
		}
		reply(w, http.StatusOK, map[string]any{"apiVersion": "v1", "kind": "PodList", "items": members})
		return
	}
	object, found := a.objects[path]
	if !found {
		reply(w, http.StatusNotFound, metav1.Status{Status: "Failure", Reason: metav1.StatusReasonNotFound})
		return
	}
	reply(w, http.StatusOK, object)
}

func reply(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func pathOf(object map[string]any) string {
	item := unstructured.Unstructured{Object: object}
	name := item.GetName()
	switch item.GetKind() {
	case "Deployment":
		return "/apis/apps/v1/namespaces/" + operatorNamespace + "/deployments/" + name
	case "Cluster":
		return "/apis/postgresql.cnpg.io/v1/namespaces/" + namespace + "/clusters/" + name
	case "PersistentVolumeClaim":
		return "/api/v1/namespaces/" + namespace + "/persistentvolumeclaims/" + name
	case "PersistentVolume":
		return "/api/v1/persistentvolumes/" + name
	default:
		return podsPath + "/" + name
	}
}

func newReleaser(t *testing.T, objects []map[string]any) (releaser, *fakeAPI, *bytes.Buffer) {
	t.Helper()
	api := &fakeAPI{objects: map[string]map[string]any{}, reads: map[string]int{}}
	for _, object := range objects {
		api.objects[pathOf(object)] = object
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	return releaser{client: client, out: out, waits: waits{confirm: time.Millisecond, poll: time.Millisecond, recover: 200 * time.Millisecond}}, api, out
}

func fixture(t *testing.T) []map[string]any {
	t.Helper()
	var objects []map[string]any
	if err := yaml.Unmarshal([]byte(stuckState), &objects); err != nil {
		t.Fatal(err)
	}
	return objects
}

// recoverPrimary acts like the operator: once the waiting pod is removed, the
// primary's pod exists again.
func recoverPrimary(ready string) func(*fakeAPI, string, string) int {
	return func(a *fakeAPI, method, path string) int {
		if method == http.MethodDelete && path == waitingPath {
			a.objects[primaryPath] = primaryPod(ready)
		}
		return 0
	}
}

func TestReleaseRemovesOnlyTheWaitingPodOnce(t *testing.T) {
	cases := map[string]func([]map[string]any){
		"copy waits for the primary": func([]map[string]any) {},
		"copy failed and restarted": func(o []map[string]any) {
			setCopy(t, o, map[string]any{"name": copyContainer, "restartCount": int64(3), "state": map[string]any{"waiting": map[string]any{}}})
		},
		"no server has room": func(o []map[string]any) {
			unstructured.RemoveNestedField(o[waitingIndex], "spec", "nodeName")
			unstructured.RemoveNestedField(o[waitingIndex], "status", "initContainerStatuses")
		},
		"empty fencing list": func(o []map[string]any) {
			set(t, o[clusterIndex], "[]", "metadata", "annotations", "cnpg.io/fencedInstances")
		},
		"operator image has a digest": func(o []map[string]any) {
			set(t, o[operatorIndex], []any{map[string]any{"image": operatorImage + "@sha256:0"}}, "spec", "template", "spec", "containers")
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			objects := fixture(t)
			change(objects)
			r, api, _ := newReleaser(t, objects)
			api.intercept = recoverPrimary("True")
			if err := r.operate(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			if len(api.writes) != 1 {
				t.Fatalf("got writes %q, want 1", api.writes)
			}
			body, found := strings.CutPrefix(api.writes[0], "DELETE "+waitingPath+" ")
			var options metav1.DeleteOptions
			if err := json.Unmarshal([]byte(body), &options); !found || err != nil {
				t.Fatalf("unexpected write %q: %v", api.writes[0], err)
			}
			if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != "waiting-uid" ||
				options.GracePeriodSeconds == nil || *options.GracePeriodSeconds != gracePeriod {
				t.Fatalf("unexpected delete options %s", body)
			}
		})
	}
}

func TestObserveNeverWrites(t *testing.T) {
	r, api, out := newReleaser(t, fixture(t))
	if err := r.operate(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(api.writes) != 0 || !strings.Contains(out.String(), "Stuck: "+primaryName) {
		t.Fatalf("writes=%q output=%q", api.writes, out.String())
	}
}

func TestReleaseRefusesAnyOtherState(t *testing.T) {
	finished := map[string]any{"name": copyContainer, "state": map[string]any{"terminated": map[string]any{"exitCode": int64(0)}}}
	cases := map[string]struct {
		want   string
		change func([]map[string]any) []map[string]any
	}{
		"another operator version": {"rehearsed version", func(o []map[string]any) []map[string]any {
			set(t, o[operatorIndex], []any{map[string]any{"image": "ghcr.io/cloudnative-pg/cloudnative-pg:1.31.01"}}, "spec", "template", "spec", "containers")
			return o
		}},
		"operator not ready": {"operator is not ready", func(o []map[string]any) []map[string]any {
			set(t, o[operatorIndex], int64(0), "status", "readyReplicas")
			return o
		}},
		"primary is changing": {"changing its primary", func(o []map[string]any) []map[string]any {
			set(t, o[clusterIndex], waitingName, "status", "targetPrimary")
			return o
		}},
		"no primary known": {"changing its primary", func(o []map[string]any) []map[string]any {
			unstructured.RemoveNestedField(o[clusterIndex], "status")
			return o
		}},
		"primary has a pod": {"still has a pod", func(o []map[string]any) []map[string]any {
			return append(o, primaryPod("False"))
		}},
		"primary pod still terminating": {"still being removed", func(o []map[string]any) []map[string]any {
			pod := primaryPod("False")
			set(t, pod, "2026-12-28T10:00:00Z", "metadata", "deletionTimestamp")
			return append(o, pod)
		}},
		"hibernated": {"stopped on purpose", func(o []map[string]any) []map[string]any {
			set(t, o[clusterIndex], "on", "metadata", "annotations", "cnpg.io/hibernation")
			return o
		}},
		"operator paused": {"stopped on purpose", func(o []map[string]any) []map[string]any {
			set(t, o[clusterIndex], "disabled", "metadata", "annotations", "cnpg.io/reconciliationLoop")
			return o
		}},
		"operator does not offer the claim": {"does not offer", func(o []map[string]any) []map[string]any {
			unstructured.RemoveNestedField(o[clusterIndex], "status", "danglingPVC")
			return o
		}},
		"primary claim of another cluster": {"does not belong", func(o []map[string]any) []map[string]any {
			unstructured.RemoveNestedField(o[claimIndex], "metadata", "ownerReferences")
			return o
		}},
		"primary claim missing": {"primary's claim", func(o []map[string]any) []map[string]any {
			return append(o[:claimIndex:claimIndex], o[volumeIndex:]...)
		}},
		"primary claim not ready": {"claim is not intact", func(o []map[string]any) []map[string]any {
			set(t, o[claimIndex], "initializing", "metadata", "annotations", "cnpg.io/pvcStatus")
			return o
		}},
		"primary claim not bound": {"claim is not intact", func(o []map[string]any) []map[string]any {
			set(t, o[claimIndex], "Lost", "status", "phase")
			return o
		}},
		"primary volume not bound": {"volume is not intact", func(o []map[string]any) []map[string]any {
			set(t, o[volumeIndex], "Released", "status", "phase")
			return o
		}},
		"database being deleted": {"being deleted", func(o []map[string]any) []map[string]any {
			set(t, o[clusterIndex], "2026-12-28T10:00:00Z", "metadata", "deletionTimestamp")
			return o
		}},
		"primary claim being deleted": {"claim is not intact", func(o []map[string]any) []map[string]any {
			set(t, o[claimIndex], "2026-12-28T10:00:00Z", "metadata", "deletionTimestamp")
			return o
		}},
		"claim belongs to a replica": {"claim is not intact", func(o []map[string]any) []map[string]any {
			set(t, o[claimIndex], "replica", "metadata", "labels", "cnpg.io/instanceRole")
			return o
		}},
		"volume bound elsewhere": {"volume is not intact", func(o []map[string]any) []map[string]any {
			set(t, o[volumeIndex], "other", "spec", "claimRef", "uid")
			return o
		}},
		"no other member": {"exactly one other member", func(o []map[string]any) []map[string]any {
			return o[:waitingIndex]
		}},
		"two other members": {"exactly one other member", func(o []map[string]any) []map[string]any {
			third := fixture(t)[waitingIndex]
			set(t, third, database+"-3", "metadata", "name")
			return append(o, third)
		}},
		"other member of another cluster": {"not a waiting member", func(o []map[string]any) []map[string]any {
			unstructured.RemoveNestedField(o[waitingIndex], "metadata", "ownerReferences")
			return o
		}},
		"other member being deleted": {"not a waiting member", func(o []map[string]any) []map[string]any {
			set(t, o[waitingIndex], "2026-12-28T10:00:00Z", "metadata", "deletionTimestamp")
			return o
		}},
		"other member runs": {"not waiting", func(o []map[string]any) []map[string]any {
			set(t, o[waitingIndex], "Running", "status", "phase")
			return o
		}},
		"claim of a finished copy": {"may hold a finished copy", func(o []map[string]any) []map[string]any {
			set(t, o[waitingClaimIndex], "ready", "metadata", "annotations", "cnpg.io/pvcStatus")
			return o
		}},
		"finished copy and no server has room": {"may hold a finished copy", func(o []map[string]any) []map[string]any {
			set(t, o[waitingClaimIndex], "ready", "metadata", "annotations", "cnpg.io/pvcStatus")
			unstructured.RemoveNestedField(o[waitingIndex], "spec", "nodeName")
			unstructured.RemoveNestedField(o[waitingIndex], "status", "initContainerStatuses")
			return o
		}},
		"claim with an unknown status": {"may hold a finished copy", func(o []map[string]any) []map[string]any {
			set(t, o[waitingClaimIndex], "detached", "metadata", "annotations", "cnpg.io/pvcStatus")
			unstructured.RemoveNestedField(o[waitingIndex], "spec", "nodeName")
			return o
		}},
		"waiting claim being deleted": {"not that of a waiting member", func(o []map[string]any) []map[string]any {
			set(t, o[waitingClaimIndex], "2026-12-28T10:00:00Z", "metadata", "deletionTimestamp")
			return o
		}},
		"fenced": {"fenced on purpose", func(o []map[string]any) []map[string]any {
			set(t, o[clusterIndex], `["*"]`, "metadata", "annotations", "cnpg.io/fencedInstances")
			return o
		}},
		"claim labelled as primary": {"not that of a waiting member", func(o []map[string]any) []map[string]any {
			set(t, o[waitingClaimIndex], "primary", "metadata", "labels", "cnpg.io/instanceRole")
			return o
		}},
		"no claim for the other member": {"other member's claim", func(o []map[string]any) []map[string]any {
			return o[:waitingClaimIndex]
		}},
		"first copy finished": {"finished its first copy", func(o []map[string]any) []map[string]any {
			setCopy(t, o, finished)
			return o
		}},
		"no first copy at all": {"not making its first copy", func(o []map[string]any) []map[string]any {
			setCopy(t, o, map[string]any{"name": "bootstrap-controller"})
			return o
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, api, _ := newReleaser(t, tc.change(fixture(t)))
			err := r.operate(t.Context(), true)
			if err == nil || errors.Is(err, errAfterWrite) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if len(api.writes) != 0 {
				t.Fatalf("refusal wrote %q", api.writes)
			}
		})
	}
}

func TestFailedReadIsNotAbsence(t *testing.T) {
	paths := []string{podsPath, primaryPath}
	for _, object := range fixture(t) {
		if object["kind"] == "Pod" {
			continue
		}
		paths = append(paths, pathOf(object))
	}
	for _, failing := range paths {
		t.Run(failing, func(t *testing.T) {
			r, api, _ := newReleaser(t, fixture(t))
			api.intercept = func(_ *fakeAPI, _, path string) int {
				if path == failing {
					return http.StatusForbidden
				}
				return 0
			}
			err := r.operate(t.Context(), true)
			if err == nil || !strings.Contains(err.Error(), "read the ") || len(api.writes) != 0 {
				t.Fatalf("err=%v writes=%q", err, api.writes)
			}
		})
	}
}

func TestChangeBetweenReadingsRefuses(t *testing.T) {
	changes := map[string]func(*fakeAPI){
		"primary returned": func(a *fakeAPI) { a.objects[primaryPath] = primaryPod("False") },
		"primary claim replaced": func(a *fakeAPI) {
			set(t, a.objects[pathOf(fixture(t)[claimIndex])], "new-uid", "metadata", "uid")
			set(t, a.objects[pathOf(fixture(t)[volumeIndex])], "new-uid", "spec", "claimRef", "uid")
		},
		"copy restarted again": func(a *fakeAPI) {
			if err := unstructured.SetNestedSlice(a.objects[waitingPath], []any{map[string]any{"name": copyContainer, "restartCount": int64(1)}}, "status", "initContainerStatuses"); err != nil {
				t.Error(err)
			}
		},
		"waiting pod replaced": func(a *fakeAPI) {
			set(t, a.objects[waitingPath], "new-uid", "metadata", "uid")
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			r, api, _ := newReleaser(t, fixture(t))
			operator := pathOf(fixture(t)[operatorIndex])
			api.intercept = func(a *fakeAPI, _, path string) int {
				if path == operator && a.reads[path] == 2 {
					change(a)
				}
				return 0
			}
			err := r.operate(t.Context(), true)
			if err == nil || !strings.Contains(err.Error(), "changed while it was checked") || len(api.writes) != 0 {
				t.Fatalf("err=%v writes=%q", err, api.writes)
			}
		})
	}
}

func TestReleaseReportsAPrimaryThatDoesNotRecover(t *testing.T) {
	r, api, _ := newReleaser(t, fixture(t))
	api.intercept = recoverPrimary("False")
	err := r.operate(t.Context(), true)
	if !errors.Is(err, errAfterWrite) || !strings.Contains(err.Error(), "not ready yet") || len(api.writes) != 1 {
		t.Fatalf("err=%v writes=%q", err, api.writes)
	}
}

func TestOneFailedVolumeReadAfterRecoveryIsRetried(t *testing.T) {
	r, api, _ := newReleaser(t, fixture(t))
	volume, failed := pathOf(fixture(t)[volumeIndex]), false
	api.intercept = func(a *fakeAPI, method, path string) int {
		recoverPrimary("True")(a, method, path)
		if len(a.writes) == 1 && path == volume && !failed {
			failed = true
			return http.StatusForbidden
		}
		return 0
	}
	if err := r.operate(t.Context(), true); err != nil || !failed {
		t.Fatalf("err=%v failed=%t", err, failed)
	}
}

func TestReleaseReportsAPrimaryOnAnotherVolume(t *testing.T) {
	r, api, _ := newReleaser(t, fixture(t))
	api.intercept = func(a *fakeAPI, method, _ string) int {
		if method == http.MethodDelete {
			a.objects[primaryPath] = primaryPod("True")
			set(t, a.objects[pathOf(fixture(t)[volumeIndex])], "other-volume", "metadata", "uid")
		}
		return 0
	}
	if err := r.operate(t.Context(), true); err == nil || !strings.Contains(err.Error(), "another volume") {
		t.Fatalf("got %v", err)
	}
}

func TestConflictingRemovalIsNotRetried(t *testing.T) {
	r, api, _ := newReleaser(t, fixture(t))
	api.intercept = func(_ *fakeAPI, method, _ string) int {
		if method == http.MethodDelete {
			return http.StatusConflict
		}
		return 0
	}
	if err := r.operate(t.Context(), true); !errors.Is(err, errAfterWrite) || len(api.writes) != 1 {
		t.Fatalf("err=%v writes=%q", err, api.writes)
	}
}

func TestRunRequiresItsWorkflow(t *testing.T) {
	valid := map[string]string{
		"KUBECONFIG": "/nonexistent", "GITHUB_WORKFLOW_REF": workflow, "GITHUB_EVENT_NAME": "workflow_dispatch",
		"GITHUB_RUN_ATTEMPT": "1", "PROD_OPERATION": releaseName, "PROD_OPERATION_CONFIRM": releaseName,
	}
	for changed, value := range map[string]string{
		"KUBECONFIG": "", "GITHUB_WORKFLOW_REF": "other", "GITHUB_EVENT_NAME": "push", "GITHUB_RUN_ATTEMPT": "2",
		"PROD_OPERATION": "other", "PROD_OPERATION_CONFIRM": observeName,
	} {
		t.Run(changed, func(t *testing.T) {
			for key, v := range valid {
				t.Setenv(key, v)
			}
			t.Setenv(changed, value)
			if err := run(); err == nil || !strings.Contains(err.Error(), "protected first-attempt dispatch") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// failingWriter accepts a number of writes and then fails.
type failingWriter struct{ accept int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.accept--; w.accept < 0 {
		return 0, errors.New("output closed")
	}
	return len(p), nil
}

// The rules in this program were read in one operator version. A chart update must
// fail here, not refuse in an emergency: read the new version, then change both.
func TestOperatorVersionMatchesTheDeployedChart(t *testing.T) {
	raw, err := os.ReadFile("../../k8s/bases/infrastructure/controllers/cloudnative-pg/helm-release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var release struct {
		Spec struct {
			Chart struct {
				Spec struct{ Version string }
			}
		}
	}
	if err := yaml.Unmarshal(raw, &release); err != nil {
		t.Fatal(err)
	}
	if got := release.Spec.Chart.Spec.Version; got != "0.30.0" || !strings.HasSuffix(operatorImage, ":1.31.0") {
		t.Fatalf("chart %q and operator %q were not read together; chart 0.30.0 ships 1.31.0", got, operatorImage)
	}
}

func TestLostOutputFailsTheRun(t *testing.T) {
	for name, tc := range map[string]struct {
		accept, wantWrites int
		wantAfterWrite     bool
	}{
		"before the removal": {accept: 0, wantWrites: 0},
		"after the removal":  {accept: 1, wantWrites: 1, wantAfterWrite: true},
		"after the recovery": {accept: 2, wantWrites: 1, wantAfterWrite: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, api, _ := newReleaser(t, fixture(t))
			api.intercept = recoverPrimary("True")
			r.out = &failingWriter{accept: tc.accept}
			err := r.operate(t.Context(), true)
			if err == nil || errors.Is(err, errAfterWrite) != tc.wantAfterWrite || len(api.writes) != tc.wantWrites {
				t.Fatalf("err=%v writes=%q", err, api.writes)
			}
		})
	}
}
