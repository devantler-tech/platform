package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	namespacePath = "/api/v1/namespaces"
	volumePath    = "/api/v1/persistentvolumes"
	veleroPath    = "/apis/velero.io/v1/namespaces/velero/"
)

// proofCluster is a small API server that answers like production: Velero
// settles backups and restores, and deleting a namespace takes its objects and
// volumes with it.
type proofCluster struct {
	t       *testing.T
	objects map[string]map[string]any // request path to object
	writes  int

	writerPhase, backupPhase, restorePhase string
	restoredReady, restoredVolume          string
	volumeCopies, failedReads, runningFor  int // runningFor counts the reads until Velero ends an operation
	backupStays, volumeStays               bool
	onCreate                               map[string]func() // object kind to what happens then

	backupSpec, restoreSpec map[string]any
	backupDeleted, removing bool

	backupTimeout, restoreTimeout string
}

func newProofCluster(t *testing.T, existing map[string]map[string]any) (*proofCluster, dynamic.Interface) {
	t.Helper()
	cluster := &proofCluster{
		t: t, objects: map[string]map[string]any{},
		writerPhase: "Succeeded", backupPhase: "Completed", restorePhase: "Completed",
		restoredReady: "True", restoredVolume: "pv-copy", volumeCopies: 1,
	}
	maps.Copy(cluster.objects, existing)
	kube, err := dynamic.NewForConfig(&rest.Config{Host: "http://cluster", Transport: cluster, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	return cluster, kube
}

// RoundTrip answers without a network, so that the tests can run on synctest's
// clock. It stands still while anything works: a busy machine uses up no limit.
func (c *proofCluster) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	answer := httptest.NewRecorder()
	c.ServeHTTP(answer, r)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return answer.Result(), nil
}

func (c *proofCluster) ServeHTTP(writer http.ResponseWriter, r *http.Request) {
	path, status := r.URL.Path, http.StatusOK
	var response any
	fail := func(code int, reason metav1.StatusReason) {
		status = code
		response = metav1.Status{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
			Status:   metav1.StatusFailure, Reason: reason, Code: int32(code),
		}
	}
	object, found := c.objects[path]
	switch {
	case r.Method == http.MethodGet && c.failedReads > 0:
		c.failedReads--
		fail(http.StatusForbidden, metav1.StatusReasonForbidden)
	case r.Method == http.MethodGet && found:
		response = c.current(object)
	case r.Method == http.MethodGet && isCollection(path):
		if path == volumePath && c.removing && c.has(veleroPath+"backups/"+restorePrefix) && !c.backupStays {
			c.t.Error("the cleanup waits before it has asked for every removal")
		}
		response = c.list(path, r.URL.Query().Get("labelSelector"))
	case r.Method == http.MethodPost:
		c.writes++
		created := &unstructured.Unstructured{}
		if err := json.NewDecoder(r.Body).Decode(created); err != nil {
			c.t.Errorf("decode %s: %v", path, err)
		}
		created.SetUID("uid")
		if created.GetName() == "" {
			created.SetName(created.GetGenerateName() + "x")
		}
		c.create(path, created.Object)
		if then := c.onCreate[created.GetKind()]; then != nil {
			then()
		}
		response = created
	case r.Method == http.MethodDelete && found:
		c.writes++
		var options metav1.DeleteOptions
		if err := json.NewDecoder(r.Body).Decode(&options); err != nil || options.Preconditions == nil || options.Preconditions.UID == nil {
			c.t.Errorf("%s is deleted without its identity: %v", path, err)
		}
		c.removing = true
		if c.runningFor > 0 {
			c.t.Errorf("%s is deleted under a running Velero operation", path)
		}
		c.remove(path)
		response = metav1.Status{Status: metav1.StatusSuccess}
	default:
		fail(http.StatusNotFound, metav1.StatusReasonNotFound)
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	if err := json.NewEncoder(writer).Encode(response); err != nil && r.Context().Err() == nil {
		c.t.Errorf("encode the response: %v", err)
	}
}

// current shows a backup or restore as running until its time is up.
func (c *proofCluster) current(object map[string]any) map[string]any {
	if kind := object["kind"]; (kind != "Backup" && kind != "Restore") || c.runningFor == 0 {
		return object
	}
	c.runningFor--
	running := maps.Clone(object)
	running["status"] = map[string]any{"phase": "InProgress"}
	return running
}

func (c *proofCluster) has(prefix string) bool {
	for path := range c.objects {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func isCollection(path string) bool {
	return path == volumePath || slices.Contains([]string{"backups", "restores", "deletebackuprequests", "podvolumebackups", "podvolumerestores"},
		strings.TrimPrefix(path, veleroPath))
}

func (c *proofCluster) list(path, selector string) map[string]any {
	items := []any{}
	for name, object := range c.objects {
		if !strings.HasPrefix(name, path+"/") {
			continue
		}
		if key, want, ok := strings.Cut(selector, "="); ok {
			if got, _, _ := unstructured.NestedString(object, "metadata", "labels", key); got != want {
				continue
			}
		}
		items = append(items, c.current(object))
	}
	return map[string]any{"apiVersion": "v1", "kind": "List", "metadata": map[string]any{}, "items": items}
}

func (c *proofCluster) create(path string, object map[string]any) {
	metadata := object["metadata"].(map[string]any)
	name := metadata["name"].(string)
	spec, _ := object["spec"].(map[string]any)
	c.objects[path+"/"+name] = object
	switch kind := object["kind"]; {
	case kind == "PersistentVolumeClaim":
		c.bind(sourceNamespace, "pv-source")
	case kind == "Pod" && name == writerName:
		object["status"] = map[string]any{"phase": c.writerPhase}
	case kind == "Pod":
		object["status"] = readiness("True")
	case kind == "Backup":
		c.backupSpec = spec
		c.backupTimeout, _, _ = unstructured.NestedString(object, "metadata", "annotations", "velero.io/pod-volume-timeout")
		object["status"] = map[string]any{"phase": c.backupPhase}
		c.copies("podvolumebackups", "velero.io/backup-name", name)
	case kind == "Restore":
		c.restoreSpec = spec
		c.restoreTimeout, _, _ = unstructured.NestedString(object, "metadata", "annotations", "velero.io/pod-volume-timeout")
		object["status"] = map[string]any{"phase": c.restorePhase}
		c.copies("podvolumerestores", "velero.io/restore-name", name)
		c.objects[namespacePath+"/"+copyNamespace] = proofSpace(copyNamespace, true)
		c.bind(copyNamespace, c.restoredVolume)
		c.objects[namespacePath+"/"+copyNamespace+"/pods/"+readerName] = map[string]any{
			"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": readerName}, "status": readiness(c.restoredReady),
		}
	case kind == "DeleteBackupRequest" && c.backupStays:
		object["status"] = map[string]any{"errors": []any{"the location is unavailable"}}
	case kind == "DeleteBackupRequest":
		if c.runningFor > 0 {
			c.t.Error("Velero refuses to delete a backup that still runs")
		}
		c.backupDeleted = true
		delete(c.objects, veleroPath+"backups/"+spec["backupName"].(string))
	}
}

func (c *proofCluster) remove(path string) {
	delete(c.objects, path)
	space, isNamespace := strings.CutPrefix(path, namespacePath+"/")
	if !isNamespace {
		return
	}
	maps.DeleteFunc(c.objects, func(name string, _ map[string]any) bool {
		return strings.HasPrefix(name, path+"/") || (name == volumePath+"/of-"+space && !c.volumeStays)
	})
}

func (c *proofCluster) bind(space, volume string) {
	c.objects[volumePath+"/of-"+space] = map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolume", "metadata": map[string]any{"name": "of-" + space},
		"spec": map[string]any{"claimRef": map[string]any{"namespace": space}},
	}
	c.objects[namespacePath+"/"+space+"/persistentvolumeclaims/"+claimName] = map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": claimName},
		"spec": map[string]any{"volumeName": volume},
	}
}

func (c *proofCluster) copies(resource, label, name string) {
	for i := range c.volumeCopies {
		c.objects[fmt.Sprintf("%s%s/%s-%d", veleroPath, resource, name, i)] = map[string]any{
			"apiVersion": "velero.io/v1", "kind": "PodVolumeCopy",
			"metadata": map[string]any{"name": name, "labels": map[string]any{label: name}}, "status": map[string]any{"phase": "Completed"},
		}
	}
}

func readiness(ready string) map[string]any {
	return map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": ready}}}
}

func proofSpace(name string, ours bool) map[string]any {
	metadata := map[string]any{"name": name, "uid": "uid"}
	if ours {
		metadata["labels"] = map[string]any{proofLabel: restoreValue}
	}
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": metadata}
}

func earlier(kind, name string) map[string]any {
	object := item(kind, name, "default", "Completed")
	object["metadata"] = map[string]any{"name": name, "uid": "uid", "labels": map[string]any{proofLabel: restoreValue}}
	return object
}

func TestProveRestore(t *testing.T) {
	day := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		now      time.Time
		existing map[string]map[string]any
		change   func(*proofCluster, context.CancelFunc)
		wantErr  string
		// untouched means that the run stopped before it made anything.
		untouched bool
		leftover  bool
	}{
		{name: "the data comes back"},
		{name: "a few failed reads do not end the proof", change: func(c *proofCluster, _ context.CancelFunc) {
			c.onCreate = map[string]func(){"Backup": func() { c.failedReads = 3 }, "DeleteBackupRequest": func() { c.failedReads = 3 }}
		}},
		{name: "what an earlier run left is cleared first", existing: map[string]map[string]any{
			namespacePath + "/" + sourceNamespace:          proofSpace(sourceNamespace, true),
			namespacePath + "/" + copyNamespace:            proofSpace(copyNamespace, true),
			veleroPath + "backups/" + restorePrefix + "1":  earlier("Backup", restorePrefix+"1"),
			veleroPath + "restores/" + restorePrefix + "1": earlier("Restore", restorePrefix+"1"),
		}},
		{
			name: "a volume without its namespace is reported", wantErr: "still present: volume of-" + copyNamespace, untouched: true,
			existing: map[string]map[string]any{volumePath + "/of-" + copyNamespace: {
				"apiVersion": "v1", "kind": "PersistentVolume", "metadata": map[string]any{"name": "of-" + copyNamespace},
				"spec": map[string]any{"claimRef": map[string]any{"namespace": copyNamespace}},
			}},
		},
		{
			name: "the restored content is wrong or missing", wantErr: "the restored data is not proven",
			change: func(c *proofCluster, _ context.CancelFunc) { c.restoredReady = "False" },
		},
		{
			name: "the copy uses the original volume", wantErr: "uses the original volume",
			change: func(c *proofCluster, _ context.CancelFunc) { c.restoredVolume = "pv-source" },
		},
		{
			name: "the content was never written", wantErr: "pod writer failed",
			change: func(c *proofCluster, _ context.CancelFunc) { c.writerPhase = "Failed" },
		},
		{
			name: "the backup is incomplete", wantErr: "did not complete cleanly in backups",
			change: func(c *proofCluster, _ context.CancelFunc) { c.backupPhase = "PartiallyFailed" },
		},
		{
			name: "the backup holds no volume data", wantErr: "want one completed volume copy in podvolumebackups, found 0",
			change: func(c *proofCluster, _ context.CancelFunc) { c.volumeCopies = 0 },
		},
		{
			name: "the restore is incomplete", wantErr: "did not complete cleanly in restores",
			change: func(c *proofCluster, _ context.CancelFunc) { c.restorePhase = "PartiallyFailed" },
		},
		{
			name: "a run cancelled during the backup still cleans up", wantErr: "context canceled",
			change: func(c *proofCluster, cancel context.CancelFunc) {
				c.onCreate = map[string]func(){"Backup": func() { cancel(); c.runningFor = 5 }}
			},
		},
		{
			name: "a run cancelled during the restore still cleans up", wantErr: "context canceled",
			change: func(c *proofCluster, cancel context.CancelFunc) {
				c.onCreate = map[string]func(){"Restore": func() { cancel(); c.runningFor = 9 }}
			},
		},
		{
			name: "a backup that stays is reported", wantErr: "Velero refused: the location is unavailable", leftover: true,
			change: func(c *proofCluster, _ context.CancelFunc) { c.backupStays = true },
		},
		{
			name: "a volume that stays is reported", wantErr: "still present: volume of-",
			change: func(c *proofCluster, _ context.CancelFunc) { c.volumeStays = true },
		},
		{
			name: "a namespace of somebody else is refused", wantErr: "does not belong to this proof", untouched: true,
			existing: map[string]map[string]any{namespacePath + "/" + copyNamespace: proofSpace(copyNamespace, false)},
		},
		{
			name: "a running backup is refused", wantErr: "has not settled", untouched: true,
			existing: map[string]map[string]any{veleroPath + "backups/other": item("Backup", "other", "default", "InProgress")},
		},
		{
			name: "the nightly window is refused", wantErr: "refused between", untouched: true,
			now: time.Date(2026, 12, 28, 2, 17, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cluster, kube := newProofCluster(t, tt.existing)
				if tt.change != nil {
					tt.change(cluster, cancel)
				}
				now := tt.now
				if now.IsZero() {
					now = day
				}

				err := proveRestore(ctx, kube, now)
				if tt.wantErr == "" && err != nil {
					t.Fatal(err)
				}
				if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
					t.Fatalf("got %v, want %q", err, tt.wantErr)
				}
				if tt.untouched {
					if cluster.writes != 0 {
						t.Errorf("the refused run changed the cluster %d times", cluster.writes)
					}
					return
				}
				for path := range cluster.objects {
					if strings.HasPrefix(path, namespacePath) || strings.HasPrefix(path, veleroPath+"restores/") ||
						(strings.HasPrefix(path, veleroPath+"backups/") && !tt.leftover) {
						t.Errorf("%s is left behind", path)
					}
				}
				if cluster.backupSpec != nil && !cluster.backupDeleted && !tt.leftover {
					t.Error("Velero was not asked to delete the backup data")
				}
			})
		})
	}
}

// The proof is worth nothing if the restored pod could make the content itself.
func TestOnlyTheBackupCanSupplyTheContent(t *testing.T) {
	const token = "backup-restore-proof-1"
	command := func(pod map[string]any, fields ...string) string {
		list, _, err := unstructured.NestedSlice(pod, "spec", "containers")
		if err != nil || len(list) != 1 {
			t.Fatalf("containers: %v %v", list, err)
		}
		words, _, err := unstructured.NestedStringSlice(list[0].(map[string]any), fields...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(words, " ")
	}
	excluded := func(pod map[string]any) string {
		value, _, _ := unstructured.NestedString(pod, "metadata", "labels", "velero.io/exclude-from-backup")
		return value
	}
	writer, reader := proofPod(token, writerName), proofPod(token, readerName)
	if excluded(writer) != "true" || excluded(reader) != "" {
		t.Error("the backup must leave out the writer and keep the reader")
	}
	if !strings.Contains(command(writer, "command"), ">/data/payload") || strings.Contains(command(reader, "command"), "/data") {
		t.Error("only the writer may write the content")
	}
	// The sum of the same command's output in the pinned image.
	const want = "2d7b7e7fcdb87d0f510797cc9ba1611f2f3e36f787d290d23d7bef5dd3e33bb4"
	if payloadSum(token) != want || !strings.Contains(command(reader, "readinessProbe", "exec", "command"), want+"  /data/payload") {
		t.Errorf("the reader does not check the written content: %s", payloadSum(token))
	}
}

// The proof must take the same route as the nightly backup, or it proves another one.
func TestProofBackupFollowsTheNightlySchedule(t *testing.T) {
	synctest.Test(t, testNightlyRoute)
}

func testNightlyRoute(t *testing.T) {
	cluster, kube := newProofCluster(t, nil)
	if err := proveRestore(t.Context(), kube, time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	policy, _, _ := unstructured.NestedString(cluster.backupSpec, "resourcePolicy", "name")
	if cluster.backupSpec["defaultVolumesToFsBackup"] != true || cluster.backupSpec["snapshotMoveData"] != true ||
		cluster.backupSpec["storageLocation"] != "default" || policy != "velero-daily-volume-policies" {
		t.Errorf("the backup takes another route: %v", cluster.backupSpec)
	}
	if cluster.backupTimeout != volumeTimeout || cluster.restoreTimeout != volumeTimeout {
		t.Errorf("a stuck proof would hold Velero for hours: %q %q", cluster.backupTimeout, cluster.restoreTimeout)
	}
	mapping, _, _ := unstructured.NestedStringMap(cluster.restoreSpec, "namespaceMapping")
	if len(mapping) != 1 || mapping[sourceNamespace] != copyNamespace {
		t.Errorf("the restore does not go to its own namespace: %v", mapping)
	}
}
