package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
)

// The state of kagent's database after its primary was lost: member 2 was the
// primary, member 3 is now.
const laggingState = `
operator: {apiVersion: apps/v1, kind: Deployment, metadata: {name: cloudnative-pg, namespace: cnpg-system},
  spec: {template: {spec: {containers: [{name: manager, image: "ghcr.io/cloudnative-pg/cloudnative-pg:1.31.0"}]}}}, status: {readyReplicas: 2}}
cluster: {apiVersion: postgresql.cnpg.io/v1, kind: Cluster, metadata: {name: kagent-db, namespace: kagent, uid: cluster-uid}, spec: {instances: 3},
  status: {currentPrimary: kagent-db-3, targetPrimary: kagent-db-3, instancesReportedState: {
    kagent-db-1: {isPrimary: false, timeLineID: 9}, kagent-db-2: {isPrimary: false}, kagent-db-3: {isPrimary: true, timeLineID: 9}}}}
claim: {apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: kagent-db-2, namespace: kagent, uid: claim-uid,
    labels: {cnpg.io/cluster: kagent-db, cnpg.io/instanceName: kagent-db-2, cnpg.io/instanceRole: replica},
    ownerReferences: [{apiVersion: postgresql.cnpg.io/v1, kind: Cluster, name: kagent-db, uid: cluster-uid, controller: true}]},
  spec: {volumeName: volume-2}, status: {phase: Bound}}
volume: {apiVersion: v1, kind: PersistentVolume, metadata: {name: volume-2, uid: volume-uid},
  spec: {claimRef: {uid: claim-uid}, persistentVolumeReclaimPolicy: Retain}, status: {phase: Bound}}
`

const (
	removedLog = `{"level":"info","record":{"message":"requested WAL segment 000000080000006700000043 has already been removed"}}`
	kagentPods = "/api/v1/namespaces/kagent/pods"
	kagentPVC  = "/api/v1/namespaces/kagent/persistentvolumeclaims/kagent-db-2"
)

func databasePod(name, ready string, since time.Duration) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "kagent", "uid": name + "-uid",
			"ownerReferences": []any{map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": "kagent-db", "uid": "cluster-uid", "controller": true}}},
		"status": map[string]any{"phase": "Running", "conditions": []any{map[string]any{
			"type": "Ready", "status": ready, "lastTransitionTime": time.Now().Add(-since).UTC().Format(time.RFC3339)}}},
	}
}

type laggingAPI struct {
	mu     sync.Mutex
	parts  map[string]map[string]any
	pods   map[string]map[string]any
	log    string
	status int // answers every write with this instead
	writes []string
	marked func(*laggingAPI)
	onRead func(a *laggingAPI, path string)
}

func (a *laggingAPI) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := request.URL.Path
	if request.Method != http.MethodGet {
		var body bytes.Buffer
		_, _ = body.ReadFrom(request.Body)
		a.writes = append(a.writes, request.Method+" "+path+" "+request.Header.Get("Content-Type")+" "+body.String())
		if a.status != 0 {
			reply(w, a.status, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure"})
			return
		}
		answer := a.pods["kagent-db-2"]
		if a.marked != nil {
			a.marked(a)
		}
		reply(w, http.StatusOK, answer)
		return
	}
	if a.onRead != nil {
		a.onRead(a, path)
	}
	byPath := map[string]string{
		"/apis/apps/v1/namespaces/cnpg-system/deployments/cloudnative-pg":  "operator",
		"/apis/postgresql.cnpg.io/v1/namespaces/kagent/clusters/kagent-db": "cluster",
		kagentPVC: "claim", "/api/v1/persistentvolumes/volume-2": "volume",
	}
	switch {
	case path == kagentPods+"/kagent-db-2/log" && request.URL.Query().Get("container") == "postgres" && request.URL.Query().Get("sinceSeconds") == "60":
		_, _ = w.Write([]byte(a.log))
	case path == kagentPods && request.URL.Query().Get("labelSelector") == "cnpg.io/cluster=kagent-db,cnpg.io/podRole=instance":
		items := []map[string]any{}
		for _, pod := range a.pods {
			items = append(items, pod)
		}
		reply(w, http.StatusOK, map[string]any{"apiVersion": "v1", "kind": "PodList", "items": items})
	case a.parts[byPath[path]] != nil:
		reply(w, http.StatusOK, a.parts[byPath[path]])
	default:
		reply(w, http.StatusNotFound, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404})
	}
}

func newLagging(t *testing.T) (releaser, *laggingAPI, *bytes.Buffer) {
	t.Helper()
	api := &laggingAPI{log: "{}\n" + removedLog + "\n", pods: map[string]map[string]any{
		"kagent-db-1": databasePod("kagent-db-1", "True", time.Hour),
		"kagent-db-2": databasePod("kagent-db-2", "False", time.Hour),
		"kagent-db-3": databasePod("kagent-db-3", "True", time.Hour),
	}}
	if err := yaml.Unmarshal([]byte(laggingState), &api.parts); err != nil {
		t.Fatal(err)
	}
	// The operator replaces the pod and the claim once the mark is set.
	api.marked = func(a *laggingAPI) {
		delete(a.pods, "kagent-db-2")
		delete(a.parts, "claim")
		a.pods["kagent-db-4"] = databasePod("kagent-db-4", "True", time.Second)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	return releaser{client: client, log: logReader(server.Client(), server.URL), out: out,
		waits: waits{confirm: time.Millisecond, poll: time.Millisecond, recover: 200 * time.Millisecond}}, api, out
}

// The portal database does not exist in this API, so these tests also prove that the
// program goes on to kagent's database when the portal database is not stuck.
func TestLaggingMemberIsMarkedOnceAndReplaced(t *testing.T) {
	r, api, out := newLagging(t)
	if err := r.operateFirst(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if len(api.writes) != 1 {
		t.Fatalf("writes: %q", api.writes)
	}
	method, body, _ := strings.Cut(api.writes[0], " application/merge-patch+json ")
	if method != "PATCH "+kagentPods+"/kagent-db-2" {
		t.Errorf("write: %q", api.writes[0])
	}
	var patch map[string]map[string]any
	if err := json.Unmarshal([]byte(body), &patch); err != nil || len(patch) != 1 || len(patch["metadata"]) != 2 || patch["metadata"]["uid"] != "kagent-db-2-uid" {
		t.Errorf("patch: %q", body)
	}
	if marks, _ := patch["metadata"]["annotations"].(map[string]any); len(marks) != 1 || marks["alpha.cnpg.io/unrecoverable"] != "true" {
		t.Errorf("patch: %q", body)
	}
	if !strings.Contains(out.String(), "3 ready members again") {
		t.Errorf("output: %q", out)
	}
}

func TestLaggingMemberIsOnlyReportedWhenObserving(t *testing.T) {
	r, api, out := newLagging(t)
	if err := r.operateFirst(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(api.writes) != 0 || !strings.Contains(out.String(), "Cannot follow: kagent-db-2") {
		t.Fatalf("writes: %q, output: %q", api.writes, out)
	}
}

func TestLaggingMemberIsRefused(t *testing.T) {
	cases := map[string]func(t *testing.T, a *laggingAPI){
		"another operator version": func(_ *testing.T, a *laggingAPI) {
			containers := []any{map[string]any{"name": "manager", "image": "ghcr.io/cloudnative-pg/cloudnative-pg:1.32.0"}}
			a.parts["operator"]["spec"] = map[string]any{"template": map[string]any{"spec": map[string]any{"containers": containers}}}
		},
		"primary is changing": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["cluster"], "kagent-db-1", "status", "targetPrimary")
		},
		"the lagging one is main": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["cluster"], "kagent-db-2", "status", "targetPrimary")
			set(t, a.parts["cluster"], "kagent-db-2", "status", "currentPrimary")
		},
		"fenced": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["cluster"], map[string]any{"cnpg.io/fencedInstances": `["kagent-db-2"]`}, "metadata", "annotations")
		},
		"hibernated": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["cluster"], map[string]any{"cnpg.io/hibernation": "on"}, "metadata", "annotations")
		},
		"two members wanted": func(t *testing.T, a *laggingAPI) { set(t, a.parts["cluster"], int64(2), "spec", "instances") },
		"another timeline": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["cluster"], int64(8), "status", "instancesReportedState", "kagent-db-1", "timeLineID")
		},
		"unknown timeline": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["cluster"], map[string]any{}, "status", "instancesReportedState")
		},
		"a member is missing": func(_ *testing.T, a *laggingAPI) { delete(a.pods, "kagent-db-1") },
		"all are ready": func(_ *testing.T, a *laggingAPI) {
			a.pods["kagent-db-2"] = databasePod("kagent-db-2", "True", time.Hour)
		},
		"two are not ready": func(_ *testing.T, a *laggingAPI) {
			a.pods["kagent-db-1"] = databasePod("kagent-db-1", "False", time.Hour)
		},
		"the primary is down": func(_ *testing.T, a *laggingAPI) {
			a.pods["kagent-db-3"], a.pods["kagent-db-2"] = databasePod("kagent-db-3", "False", time.Hour), databasePod("kagent-db-2", "True", time.Hour)
		},
		"it may still start": func(_ *testing.T, a *laggingAPI) {
			a.pods["kagent-db-2"] = databasePod("kagent-db-2", "False", time.Minute)
		},
		"it is not running": func(t *testing.T, a *laggingAPI) { set(t, a.pods["kagent-db-2"], "Pending", "status", "phase") },
		"it is being removed": func(t *testing.T, a *laggingAPI) {
			set(t, a.pods["kagent-db-2"], "2026-12-31T06:00:00Z", "metadata", "deletionTimestamp")
		},
		"it is someone else's": func(_ *testing.T, a *laggingAPI) {
			a.pods["kagent-db-2"]["metadata"].(map[string]any)["ownerReferences"] = []any{}
		},
		"volume would be lost": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["volume"], "Delete", "spec", "persistentVolumeReclaimPolicy")
		},
		"claim of the primary": func(t *testing.T, a *laggingAPI) {
			set(t, a.parts["claim"], map[string]any{"cnpg.io/instanceName": "kagent-db-2", "cnpg.io/instanceRole": "primary"}, "metadata", "labels")
		},
		"volume of another": func(t *testing.T, a *laggingAPI) { set(t, a.parts["volume"], "other", "spec", "claimRef", "uid") },
		"log says nothing":  func(_ *testing.T, a *laggingAPI) { a.log = `{"msg":"redo in progress"}` },
		"it catches up meanwhile": func(_ *testing.T, a *laggingAPI) {
			reads := 0
			a.onRead = func(a *laggingAPI, path string) {
				if strings.HasSuffix(path, "/log") {
					if reads++; reads == 2 {
						a.log = ""
					}
				}
			}
		},
		"it was recreated meanwhile": func(_ *testing.T, a *laggingAPI) {
			reads := 0
			a.onRead = func(a *laggingAPI, path string) {
				if path == kagentPods {
					if reads++; reads == 2 {
						a.pods["kagent-db-2"]["metadata"].(map[string]any)["uid"] = "new-uid"
					}
				}
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r, api, _ := newLagging(t)
			change(t, api)
			err := r.operateFirst(t.Context(), true)
			if err == nil || errors.Is(err, errAfterWrite) || len(api.writes) != 0 {
				t.Fatalf("error %v, writes %q", err, api.writes)
			}
		})
	}
}

func TestLaggingMemberFailureAfterTheMark(t *testing.T) {
	cases := map[string]func(a *laggingAPI){
		"the API refuses the mark":  func(a *laggingAPI) { a.status = http.StatusConflict },
		"the operator does nothing": func(a *laggingAPI) { a.marked = nil },
		"the claim stays": func(a *laggingAPI) {
			a.marked = func(a *laggingAPI) { a.pods["kagent-db-2"] = databasePod("kagent-db-2", "True", time.Second) }
		},
		"the new copy is not ready": func(a *laggingAPI) {
			a.marked = func(a *laggingAPI) {
				delete(a.parts, "claim")
				delete(a.pods, "kagent-db-2")
				a.pods["kagent-db-4"] = databasePod("kagent-db-4", "False", time.Second)
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r, api, _ := newLagging(t)
			change(api)
			if err := r.operateFirst(t.Context(), true); !errors.Is(err, errAfterWrite) || len(api.writes) != 1 {
				t.Fatalf("error %v, writes %q", err, api.writes)
			}
		})
	}
}

// A portal database that was stuck and whose release failed must not be followed by
// a second change.
func TestOnlyOneStateIsEnded(t *testing.T) {
	r, api, _ := newReleaser(t, fixture(t))
	r.log = func(_ context.Context, _, _, _ string) (string, error) {
		t.Error("looked at the second database")
		return "", nil
	}
	if err := r.operateFirst(t.Context(), true); !errors.Is(err, errAfterWrite) || len(api.writes) != 1 {
		t.Fatalf("error %v, writes %q", err, api.writes)
	}
}
