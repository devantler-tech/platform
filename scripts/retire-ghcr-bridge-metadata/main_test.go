package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	fixtureNodePath  = "/api/v1/nodes"
	fixtureLeasePath = "/apis/coordination.k8s.io/v1/namespaces/flux-system/leases/ghcr-auth-refresh"
	fixtureKey       = "platform.devantler.tech/ghcr-pull-verified-revision-v2"
	fixturePatch     = `[{"op":"test","path":"/metadata/uid","value":"node-uid"},{"op":"test","path":"/metadata/annotations/platform.devantler.tech~1ghcr-pull-verified-revision-v2","value":""},{"op":"remove","path":"/metadata/annotations/platform.devantler.tech~1ghcr-pull-verified-revision-v2"}]`
)

type fixtureAPI struct {
	mu             sync.Mutex
	annotations    map[string]string
	lease          bool
	holder         string
	patches        int
	deletes        int
	replacement    bool
	postRetirement bool
	patchConflict  bool
	ignoredPatch   bool
	paginatedNodes bool
}

func (f *fixtureAPI) node() map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Node",
		"metadata": map[string]any{"name": "worker", "uid": "node-uid", "annotations": f.annotations},
	}
}

func (f *fixtureAPI) handler(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == fixtureNodePath:
		page := ""
		if f.paginatedNodes {
			page = "next"
		}
		writeFixtureJSON(t, w, map[string]any{
			"apiVersion": "v1", "kind": "NodeList", "metadata": map[string]string{"continue": page},
			"items": []map[string]any{f.node()},
		})
	case r.Method == http.MethodPatch && r.URL.Path == fixtureNodePath+"/worker":
		f.patches++
		var got, want []patchOperation
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, "invalid patch", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(fixturePatch), &want); err != nil ||
			r.Header.Get("Content-Type") != "application/json-patch+json" || !reflect.DeepEqual(got, want) ||
			f.patchConflict {
			writeStatus(t, w, http.StatusConflict, "Conflict")
			return
		}
		if !f.ignoredPatch {
			delete(f.annotations, fixtureKey)
		}
		writeFixtureJSON(t, w, f.node())
	case r.URL.Path == fixtureLeasePath && r.Method == http.MethodGet:
		if !f.lease {
			writeStatus(t, w, http.StatusNotFound, "NotFound")
			return
		}
		createdAt := "2026-08-10T05:31:02Z"
		if f.postRetirement {
			createdAt = "2026-12-01T10:00:00Z"
		}
		writeFixtureJSON(t, w, map[string]any{
			"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
			"metadata": map[string]string{"name": leaseName, "uid": "lease-uid", "resourceVersion": "42", "creationTimestamp": createdAt},
			"spec":     map[string]any{"holderIdentity": f.holder, "leaseDurationSeconds": 1, "renewTime": "2026-11-15T01:26:00Z"},
		})
	case r.URL.Path == fixtureLeasePath && r.Method == http.MethodDelete:
		f.deletes++
		var got metav1.DeleteOptions
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got.Preconditions == nil ||
			got.Preconditions.UID == nil || *got.Preconditions.UID != "lease-uid" ||
			got.Preconditions.ResourceVersion == nil || *got.Preconditions.ResourceVersion != "42" ||
			f.replacement {
			writeStatus(t, w, http.StatusConflict, "Conflict")
			return
		}
		f.lease = false
		writeStatus(t, w, http.StatusOK, "")
	default:
		writeStatus(t, w, http.StatusBadRequest, "BadRequest")
	}
}

func writeStatus(t *testing.T, w http.ResponseWriter, code int32, reason metav1.StatusReason) {
	t.Helper()
	w.WriteHeader(int(code))
	writeFixtureJSON(t, w, metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Code: code, Reason: reason,
	})
}

func writeFixtureJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("write fixture response: %v", err)
	}
}

func TestRetire(t *testing.T) {
	cases := []struct {
		name        string
		change      func(*fixtureAPI)
		wantError   bool
		wantPatches int
		wantDeletes int
		wantLease   bool
	}{
		{name: "delete exact metadata and verify a repeated run", wantPatches: 1, wantDeletes: 1},
		{name: "active lease blocks all writes", change: func(f *fixtureAPI) { f.holder = "current-holder" }, wantError: true, wantLease: true},
		{name: "new lease with old renewal time blocks all writes", change: func(f *fixtureAPI) { f.postRetirement = true }, wantError: true, wantLease: true},
		{name: "unknown annotation blocks all writes", change: func(f *fixtureAPI) { f.annotations[annotationPrefix+"future"] = "" }, wantError: true, wantLease: true},
		{name: "partial inventory blocks all writes", change: func(f *fixtureAPI) { f.paginatedNodes = true }, wantError: true, wantLease: true},
		{name: "changed annotation stops lease deletion", change: func(f *fixtureAPI) { f.patchConflict = true }, wantError: true, wantPatches: 1, wantLease: true},
		{name: "replacement lease survives conflict", change: func(f *fixtureAPI) { f.replacement = true }, wantError: true, wantPatches: 1, wantDeletes: 1, wantLease: true},
		{name: "readback catches leftover annotation", change: func(f *fixtureAPI) { f.ignoredPatch = true }, wantError: true, wantPatches: 1, wantLease: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixtureAPI{lease: true, annotations: map[string]string{fixtureKey: "", "example.test/keep": "retained"}}
			if tc.change != nil {
				tc.change(f)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler(t, w, r)
			}))
			defer server.Close()
			client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			err = retire(t.Context(), client)
			if (err != nil) != tc.wantError {
				t.Fatalf("retire returned %v, want error %t", err, tc.wantError)
			}
			if err == nil {
				if err := retire(t.Context(), client); err != nil {
					t.Fatalf("retry against already-clean state: %v", err)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.patches != tc.wantPatches || f.deletes != tc.wantDeletes || f.lease != tc.wantLease {
				t.Fatalf("patches=%d deletes=%d lease=%t", f.patches, f.deletes, f.lease)
			}
			if f.annotations["example.test/keep"] != "retained" {
				t.Fatal("unrelated annotation changed")
			}
		})
	}
}

func TestRunRequiresApprovedWorkflow(t *testing.T) {
	t.Setenv("GITHUB_WORKFLOW_REF", "invalid")
	if err := run(); err == nil || err.Error() != "bridge cleanup requires its protected first-attempt dispatch" {
		t.Fatalf("unexpected local invocation result: %v", err)
	}
}
