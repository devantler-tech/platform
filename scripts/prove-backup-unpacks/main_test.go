package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	older  = "velero-daily-full-20261223021710"
	newest = "velero-daily-full-20261224021711"
)

type settled map[string]string // object name to phase

func TestProve(t *testing.T) {
	defer func(production time.Duration) { pollInterval = production }(pollInterval)
	pollInterval = time.Millisecond
	day := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	completed := map[string]any{"phase": "Completed"}
	good := settled{older: "Completed", newest: "Completed"}
	with := func(name, state string) settled {
		result := maps.Clone(good)
		result[name] = state
		return result
	}

	tests := []struct {
		name      string
		now       time.Time
		backups   settled
		restores  settled
		location  string
		namespace bool
		records   int
		status    map[string]any
		cancelled bool
		wantErr   string
		created   bool
	}{
		{name: "clean unpack", backups: good, status: completed, created: true},
		{
			name:    "a backup stuck in deletion does not block the proof",
			backups: with("velero-daily-full-20261209021726", "Deleting"), status: completed, created: true,
		},
		{
			name: "unpack failure", backups: good, wantErr: "did not unpack", created: true,
			status: map[string]any{"phase": "PartiallyFailed", "errors": 1},
		},
		{
			name: "completed with errors", backups: good, wantErr: "did not unpack", created: true,
			status: map[string]any{"phase": "Completed", "errors": 1},
		},
		{
			name: "an empty backup only warns", backups: good, wantErr: "did not unpack", created: true,
			status: map[string]any{"phase": "Completed", "warnings": 1},
		},
		{
			name: "something was restored", backups: good, wantErr: "restored an object", created: true,
			status: map[string]any{"phase": "Completed", "progress": map[string]any{"itemsRestored": 1}},
		},
		{
			name: "only the volume copy records were counted", backups: good, records: 4, created: true,
			status: map[string]any{"phase": "Completed", "progress": map[string]any{"itemsRestored": 4}},
		},
		{
			name: "an object was restored beside the volume copy records", backups: good, records: 4,
			wantErr: "restored an object", created: true,
			status: map[string]any{"phase": "Completed", "progress": map[string]any{"itemsRestored": 5}},
		},
		{
			name: "a volume copy record is missing", backups: good, records: 4,
			wantErr: "does not hold all", created: true,
			status: map[string]any{"phase": "Completed", "progress": map[string]any{"itemsRestored": 3}},
		},
		{
			name: "an unpack failure is named before missing records", backups: good, records: 4,
			wantErr: "did not unpack", created: true,
			status: map[string]any{"phase": "PartiallyFailed", "errors": 1},
		},
		{name: "the volume copy records cannot be counted", backups: good, records: -1, wantErr: "count the volume copy records"},
		{
			name: "a cancelled run still cleans up", backups: good, wantErr: "context canceled", created: true,
			status: map[string]any{"phase": "InProgress"}, cancelled: true,
		},
		{name: "window start", now: time.Date(2026, 12, 24, 1, 30, 0, 0, time.UTC), backups: good, wantErr: "refused between"},
		{name: "window end", now: time.Date(2026, 12, 24, 5, 45, 0, 0, time.UTC), backups: good, wantErr: "refused between"},
		{name: "the namespace exists", backups: good, namespace: true, wantErr: "would not be empty"},
		{name: "a backup is running", backups: with("other", "InProgress"), wantErr: "has not settled"},
		{name: "a backup has no phase", backups: with("other", ""), wantErr: "has not settled"},
		{name: "a restore is running", backups: good, restores: settled{"other": "InProgress"}, wantErr: "has not settled"},
		{name: "no nightly backup", backups: settled{"actual-budget-v1-1": "Completed"}, wantErr: "no nightly backup"},
		{name: "an older backup never stands in", backups: with(newest, "PartiallyFailed"), wantErr: "is not Completed"},
		{name: "another location", backups: good, location: "previous", wantErr: "is not Completed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			location := tt.location
			if location == "" {
				location = "default"
			}
			const base = "/apis/velero.io/v1/namespaces/velero/"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var request, proofRestore *unstructured.Unstructured
			deleted := false
			// A cancelled request returns while its handler still runs, so the
			// cleanup's next request can overlap it.
			var handling sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
				handling.Lock()
				defer handling.Unlock()
				writer.Header().Set("Content-Type", "application/json")
				var response any
				status := http.StatusOK
				missing := metav1.Status{
					TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
					Status:   metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound,
				}
				switch path := r.Method + " " + r.URL.Path; {
				case path == "GET /api/v1/namespaces/"+absentNamespace:
					response = item("Namespace", absentNamespace, "", "Active")
					if !tt.namespace {
						status, response = http.StatusNotFound, missing
					}
				case path == "GET "+base+"backups":
					response = list("Backup", location, tt.backups)
				case path == "GET "+base+"restores":
					response = list("Restore", "", tt.restores)
				case path == "GET /apis/velero.io/v2alpha1/namespaces/velero/datauploads":
					if got := r.URL.Query().Get("labelSelector"); got != "velero.io/backup-name="+newest {
						t.Errorf("counted the volume copy records of %q", got)
					}
					uploads := settled{}
					for i := range tt.records {
						uploads[fmt.Sprintf("%s-%d", newest, i)] = "Completed"
					}
					response = list("DataUpload", "", uploads)
					if tt.records < 0 {
						status, response = http.StatusNotFound, missing
					}
				case path == "POST "+base+"restores" && request == nil:
					request = &unstructured.Unstructured{}
					if err := json.NewDecoder(r.Body).Decode(request); err != nil {
						t.Errorf("decode restore: %v", err)
					}
					proofRestore = request.DeepCopy()
					proofRestore.SetUID("proof-uid")
					proofRestore.Object["status"] = tt.status
					response = proofRestore
				case proofRestore != nil && path == "GET "+base+"restores/"+proofRestore.GetName():
					response = proofRestore
					if tt.cancelled {
						cancel()
					}
					if deleted {
						status, response = http.StatusNotFound, missing
					}
				case proofRestore != nil && path == "DELETE "+base+"restores/"+proofRestore.GetName():
					var options metav1.DeleteOptions
					if err := json.NewDecoder(r.Body).Decode(&options); err != nil || options.Preconditions == nil ||
						options.Preconditions.UID == nil || *options.Preconditions.UID != "proof-uid" {
						t.Errorf("delete request does not name the proof restore's identity: %v %v", options, err)
					}
					deleted = true
					response = metav1.Status{Status: metav1.StatusSuccess}
				default:
					t.Errorf("unexpected Kubernetes request %s", path)
					status, response = http.StatusBadRequest, missing
				}
				writer.WriteHeader(status)
				if err := json.NewEncoder(writer).Encode(response); err != nil {
					t.Errorf("encode Kubernetes response: %v", err)
				}
			}))
			defer server.Close()
			kube, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			now := tt.now
			if now.IsZero() {
				now = day
			}

			proved, err := prove(ctx, kube, now)
			if tt.wantErr == "" && (err != nil || proved != newest) {
				t.Fatalf("got %q, %v; want %s proved", proved, err, newest)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
			if (request != nil) != tt.created || deleted != tt.created {
				t.Fatalf("restore created %t and deleted %t, want both %t", request != nil, deleted, tt.created)
			}
			if request != nil {
				want := map[string]any{
					"backupName": newest, "includedNamespaces": []any{absentNamespace}, "includedResources": []any{"configmaps"},
					"includeClusterResources": false, "restorePVs": false, "existingResourcePolicy": "none",
				}
				if got := request.Object["spec"]; !reflect.DeepEqual(got, want) {
					t.Fatalf("the restore is not empty by construction: %v", got)
				}
			}
		})
	}
}

func item(kind, name, location, state string) map[string]any {
	return map[string]any{
		"apiVersion": "velero.io/v1", "kind": kind, "metadata": map[string]any{"name": name},
		"spec": map[string]any{"storageLocation": location}, "status": map[string]any{"phase": state},
	}
}

func list(kind, location string, objects settled) map[string]any {
	items := []any{}
	for name, state := range objects {
		items = append(items, item(kind, name, location, state))
	}
	return map[string]any{"apiVersion": "velero.io/v1", "kind": kind + "List", "metadata": map[string]any{}, "items": items}
}
