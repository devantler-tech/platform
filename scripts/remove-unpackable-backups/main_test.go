package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	stuck    = "velero-daily-full-20261209021726"
	expired  = "velero-daily-full-20261210021727"
	waiting  = "velero-daily-full-20261223021710"
	newest   = "velero-daily-full-20261224021722"
	previous = "velero-daily-full-20261208021725"
)

var day = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

type object = map[string]any

type fakeStore struct {
	objects  map[string]bool
	stubborn bool // the archive cannot be removed
	removed  []string
}

func (f *fakeStore) list(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func (f *fakeStore) remove(_ context.Context, key string) error {
	f.removed = append(f.removed, key)
	if !f.stubborn {
		delete(f.objects, key)
	}
	return nil
}

func folder(name string) string { return "velero-recovery/backups/" + name + "/" }

type world struct {
	objects []object
	bucket  *fakeStore
	now     time.Time
	velero  string // "", "fails", "fails once", "keeps objects", "keeps records"
	refused int    // reads the API still refuses once a deletion was requested
	asked   bool
}

// healthy has two expired backups of the range, one still waiting, one at the
// earlier location and a good newest one.
func healthy() *world {
	w := &world{now: day, bucket: &fakeStore{objects: map[string]bool{}}}
	w.objects = append(w.objects, object{
		"apiVersion": "velero.io/v1", "kind": "BackupStorageLocation",
		"metadata": object{"name": "default", "namespace": "velero"},
		"spec": object{
			"accessMode": "ReadWrite", "credential": object{"name": "velero-repo-credentials", "key": "cloud"},
			"objectStorage": object{"bucket": "platform-recovery", "prefix": "velero-recovery"},
		},
		"status": object{"phase": "Available"},
	})
	for name, facts := range map[string][3]string{
		stuck:    {"default", "Deleting", "2026-12-23T02:17:26Z"},
		expired:  {"default", "Completed", "2026-12-24T02:17:27Z"},
		waiting:  {"default", "Completed", "2027-01-06T02:17:10Z"},
		previous: {"previous", "Completed", "2026-12-22T02:17:25Z"},
		newest:   {"default", "Completed", "2027-01-07T02:17:22Z"},
	} {
		w.objects = append(w.objects,
			object{
				"apiVersion": "velero.io/v1", "kind": "Backup",
				"metadata": object{"name": name, "namespace": "velero", "uid": "uid-" + name},
				"spec":     object{"storageLocation": facts[0]},
				"status": object{
					"phase": facts[1], "expiration": facts[2], "startTimestamp": "2026-12-24T02:17:22Z",
					"backupItemOperationsAttempted": int64(1),
				},
			},
			object{
				"apiVersion": "velero.io/v2alpha1", "kind": "DataUpload",
				"metadata": object{"name": name + "-copy", "namespace": "velero", "labels": object{backupLabel: name}},
				"spec":     object{"backupStorageLocation": "default", "sourceNamespace": "umami", "sourcePVC": "umami-db-11"},
				"status":   object{"phase": "Completed", "snapshotID": "snapshot-" + name},
			})
		for _, file := range []string{"velero-backup.json", name + ".tar.gz", name + "-logs.gz"} {
			w.bucket.objects[folder(name)+file] = true
		}
	}
	return w
}

func (w *world) find(kind, name string) object {
	for _, item := range w.objects {
		if item["kind"] == kind && item["metadata"].(object)["name"] == name {
			return item
		}
	}
	panic("no " + kind + " " + name)
}

func (w *world) add(kind, version, name, phase string) {
	w.objects = append(w.objects, object{
		"apiVersion": version, "kind": kind, "metadata": object{"name": name, "namespace": "velero"},
		"spec": object{"storageLocation": "default"}, "status": object{"phase": phase},
	})
}

// client serves the objects as a Kubernetes API. It also plays the parts of
// Velero's deletion this relies on: Velero refuses while the archive exists, and
// deletes only the volume copies it was told of.
func (w *world) client(t *testing.T) dynamic.Interface {
	t.Helper()
	plurals := map[string]string{
		"Backup": "backups", "Restore": "restores", "DeleteBackupRequest": "deletebackuprequests",
		"BackupStorageLocation": "backupstoragelocations", "DataUpload": "datauploads", "ConfigMap": "configmaps",
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		_, rest, _ := strings.Cut(r.URL.Path, "/namespaces/velero/")
		resource, name, _ := strings.Cut(rest, "/")
		answer := func(status int, body any) {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(status)
			if err := json.NewEncoder(writer).Encode(body); err != nil {
				t.Errorf("encode: %v", err)
			}
		}
		refuse := func(status int, reason metav1.StatusReason) {
			answer(status, metav1.Status{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
				Status:   metav1.StatusFailure, Reason: reason, Code: int32(status),
			})
		}
		index := func(name string) int {
			return slices.IndexFunc(w.objects, func(item object) bool {
				return plurals[item["kind"].(string)] == resource && item["metadata"].(object)["name"] == name
			})
		}
		if w.asked && w.refused > 0 && r.Method == http.MethodGet && name != "" {
			w.refused--
			refuse(http.StatusForbidden, metav1.StatusReasonForbidden)
			return
		}
		switch {
		case r.Method == http.MethodDelete && resource == "configmaps" && strings.HasSuffix(name, "-copies") && index(name) >= 0:
			w.objects = slices.Delete(w.objects, index(name), index(name)+1)
			answer(http.StatusOK, metav1.Status{Status: metav1.StatusSuccess})
		case r.Method == http.MethodGet && name == "":
			selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
			if err != nil {
				t.Errorf("selector: %v", err)
			}
			items := []any{}
			for _, item := range w.objects {
				if plurals[item["kind"].(string)] == resource && selector.Matches(labels.Set(labelsOf(item))) {
					items = append(items, item)
				}
			}
			answer(http.StatusOK, object{"apiVersion": "v1", "kind": "List", "metadata": object{}, "items": items})
		case r.Method == http.MethodGet:
			if at := index(name); at >= 0 {
				answer(http.StatusOK, w.objects[at])
				return
			}
			refuse(http.StatusNotFound, metav1.StatusReasonNotFound)
		case r.Method == http.MethodPost && (resource == "configmaps" || resource == "deletebackuprequests"):
			var item object
			if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
				t.Errorf("decode: %v", err)
			}
			if index(item["metadata"].(object)["name"].(string)) >= 0 {
				refuse(http.StatusConflict, metav1.StatusReasonAlreadyExists)
				return
			}
			w.objects = append(w.objects, item)
			if resource == "deletebackuprequests" {
				w.deleteBackup(t, item)
			}
			answer(http.StatusCreated, item)
		default:
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, r.URL.Path)
			refuse(http.StatusForbidden, metav1.StatusReasonForbidden)
		}
	}))
	t.Cleanup(server.Close)
	kube, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: 1000, Burst: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

func (w *world) deleteBackup(t *testing.T, request object) {
	name := request["spec"].(object)["backupName"].(string)
	if got := labelsOf(request); got[backupLabel] != name || got[uidLabel] != "uid-"+name {
		t.Errorf("the request does not name the backup's identity: %v", got)
	}
	w.asked = true
	if w.bucket.objects[folder(name)+name+".tar.gz"] {
		t.Errorf("the deletion of %s was requested while its archive exists", name)
	}
	if strings.HasPrefix(w.velero, "fails") {
		if w.velero == "fails once" {
			w.velero = ""
		}
		// Velero drops its list and the volume copy records even when it fails.
		w.objects = slices.DeleteFunc(w.objects, func(item object) bool {
			return (item["kind"] == "ConfigMap" || item["kind"] == "DataUpload") && labelsOf(item)[backupLabel] == name
		})
		request["status"] = object{"phase": "Processed", "errors": []any{"error invoking delete item actions"}}
		return
	}
	record := w.find("ConfigMap", name+"-copy-info")
	want := object{
		"volumeNamespace": "umami", "backupStorageLocation": "default", "snapshotID": "snapshot-" + name,
		"repositoryType": "kopia", "source": "umami/umami-db-11", "uploaderType": "kopia", "repoIdentifier": "",
	}
	if !reflect.DeepEqual(record["data"], want) || labelsOf(record)[copyListLabel] != "true" {
		t.Errorf("wrong volume copy record: %v", record)
	}
	w.objects = slices.DeleteFunc(w.objects, func(item object) bool {
		if w.velero == "keeps records" && item["kind"] == "DataUpload" {
			return false
		}
		return item["metadata"].(object)["name"] == name || labelsOf(item)[backupLabel] == name
	})
	if w.velero != "keeps objects" {
		maps.DeleteFunc(w.bucket.objects, func(key string, _ bool) bool { return strings.HasPrefix(key, folder(name)) })
	}
}

func labelsOf(item object) map[string]string {
	result := map[string]string{}
	values, _ := item["metadata"].(object)["labels"].(object)
	for key, value := range values {
		result[key] = value.(string)
	}
	return result
}

func TestRemoveExpired(t *testing.T) {
	pollInterval, pollLimit = time.Millisecond, 200*time.Millisecond
	set := func(kind, name string, value any, fields ...string) func(*world) {
		return func(w *world) {
			if err := unstructured.SetNestedField(w.find(kind, name), value, fields...); err != nil {
				panic(err)
			}
		}
	}
	tests := []struct {
		name    string
		change  func(*world)
		want    []string
		wantErr string
		touched bool // archives may have been removed
	}{
		{name: "both expired backups go", want: []string{stuck, expired}, touched: true},
		{
			name: "an archive an earlier run removed", want: []string{stuck, expired}, touched: true,
			change: func(w *world) { delete(w.bucket.objects, folder(stuck)+stuck+".tar.gz") },
		},
		{
			name: "the same record from an earlier run", want: []string{stuck, expired}, touched: true,
			change: func(w *world) {
				w.objects = append(w.objects, object{
					"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": object{"name": stuck + "-copy-info", "namespace": "velero", "labels": object{backupLabel: stuck, copyListLabel: "true"}},
					"data": object{
						"volumeNamespace": "umami", "backupStorageLocation": "default", "snapshotID": "snapshot-" + stuck,
						"repositoryType": "kopia", "source": "umami/umami-db-11", "uploaderType": "kopia", "repoIdentifier": "",
					},
				})
			},
		},
		{
			name: "a different record", wantErr: "a different record",
			change: func(w *world) {
				w.objects = append(w.objects, object{
					"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{"name": stuck + "-copy-info", "namespace": "velero"},
				})
			},
		},
		{name: "nothing has expired", change: func(w *world) {
			set("Backup", stuck, "2027-01-01T00:00:00Z", "status", "expiration")(w)
			set("Backup", expired, "2027-01-01T00:00:00Z", "status", "expiration")(w)
		}},
		{name: "an expired backup of the range elsewhere stays", change: set("Backup", expired, "previous", "spec", "storageLocation"), want: []string{stuck}, touched: true},
		{name: "no expiration", change: set("Backup", expired, "", "status", "expiration"), wantErr: "expires"},
		{name: "window start", change: func(w *world) { w.now = time.Date(2026, 12, 24, 1, 30, 0, 0, time.UTC) }, wantErr: "refused between"},
		{name: "window end", change: func(w *world) { w.now = time.Date(2026, 12, 24, 5, 45, 0, 0, time.UTC) }, wantErr: "refused between"},
		{name: "another bucket", change: set("BackupStorageLocation", "default", "other", "spec", "objectStorage", "bucket"), wantErr: "not the reviewed one"},
		{name: "another prefix", change: set("BackupStorageLocation", "default", "other", "spec", "objectStorage", "prefix"), wantErr: "not the reviewed one"},
		{name: "a read-only location", change: set("BackupStorageLocation", "default", "ReadOnly", "spec", "accessMode"), wantErr: "not the reviewed one"},
		{name: "an unavailable location", change: set("BackupStorageLocation", "default", "Unavailable", "status", "phase"), wantErr: "not the reviewed one"},
		{name: "a running backup", change: func(w *world) { w.add("Backup", "velero.io/v1", "other", "InProgress") }, wantErr: "has not settled"},
		{name: "a good backup being deleted", change: set("Backup", newest, "Deleting", "status", "phase"), wantErr: "has not settled"},
		{name: "a running restore", change: func(w *world) { w.add("Restore", "velero.io/v1", "other", "InProgress") }, wantErr: "has not settled"},
		{name: "a running deletion", change: func(w *world) { w.add("DeleteBackupRequest", "velero.io/v1", "other", "InProgress") }, wantErr: "has not settled"},
		{name: "a failed newest backup", change: set("Backup", newest, "PartiallyFailed", "status", "phase"), wantErr: "the newest nightly backup"},
		{name: "an old newest backup", change: set("Backup", newest, "2026-12-23T06:59:00Z", "status", "startTimestamp"), wantErr: "older than 26 hours"},
		{
			name: "no good backup yet", wantErr: "the newest nightly backup",
			change: func(w *world) {
				w.objects = slices.DeleteFunc(w.objects, func(item object) bool { return item["metadata"].(object)["name"] == newest })
			},
		},
		{name: "a missing volume copy", change: set("Backup", stuck, int64(2), "status", "backupItemOperationsAttempted"), wantErr: "records 1 volume copies"},
		{name: "an incomplete volume copy", change: set("DataUpload", stuck+"-copy", "", "status", "snapshotID"), wantErr: "not a complete Velero copy"},
		{name: "a volume copy elsewhere", change: set("DataUpload", stuck+"-copy", "previous", "spec", "backupStorageLocation"), wantErr: "not a complete Velero copy"},
		{name: "another data mover", change: set("DataUpload", stuck+"-copy", "other", "spec", "datamover"), wantErr: "not a complete Velero copy"},
		{name: "an empty listing", change: func(w *world) { clear(w.bucket.objects) }, wantErr: "metadata is not in the bucket"},
		{name: "an archive that stays", change: func(w *world) { w.bucket.stubborn = true }, wantErr: "still in the bucket", touched: true},
		{name: "Velero fails", change: func(w *world) { w.velero = "fails" }, wantErr: "the deletion failed", touched: true},
		{name: "Velero fails once", change: func(w *world) { w.velero = "fails once" }, want: []string{stuck, expired}, touched: true},
		{name: "reads fail while Velero works", change: func(w *world) { w.refused = 3 }, want: []string{stuck, expired}, touched: true},
		{
			name: "a backup went without its record", wantErr: "nothing confirmed",
			change: func(w *world) {
				w.objects = append(w.objects, object{
					"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": object{"name": "gone-copies", "namespace": "velero", "labels": object{recordLabel: "gone"}},
				})
			},
		},
		{
			name: "a record of another backup", wantErr: "does not belong",
			change: func(w *world) {
				w.objects = append(w.objects, object{
					"apiVersion": "v1", "kind": "ConfigMap", "data": object{"uid": "other", "lists": "[]"},
					"metadata": object{"name": stuck + "-copies", "namespace": "velero", "labels": object{recordLabel: stuck}},
				})
			},
		},
		{name: "objects are left", change: func(w *world) { w.velero = "keeps objects" }, wantErr: "2 objects of the backup are still", touched: true},
		{name: "records are left", change: func(w *world) { w.velero = "keeps records" }, wantErr: "1 datauploads of the backup are left", touched: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := healthy()
			if tt.change != nil {
				tt.change(w)
			}
			kube := w.client(t)
			before := maps.Clone(w.bucket.objects)
			removed, err := removeExpired(t.Context(), kube,
				func(context.Context, dynamic.Interface) (store, error) { return w.bucket, nil }, func() time.Time { return w.now })
			if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got error %v, want %q", err, tt.wantErr)
			}
			if !slices.Equal(removed, tt.want) {
				t.Fatalf("removed %v, want %v", removed, tt.want)
			}
			if !tt.touched && !maps.Equal(before, w.bucket.objects) {
				t.Fatal("the bucket changed")
			}
			for _, key := range w.bucket.removed {
				if key != folder(stuck)+stuck+".tar.gz" && key != folder(expired)+expired+".tar.gz" {
					t.Fatalf("removed an object that is not an expired backup's archive: %s", key)
				}
			}
			for key := range before {
				if !strings.HasPrefix(key, folder(stuck)) && !strings.HasPrefix(key, folder(expired)) && !w.bucket.objects[key] {
					t.Fatalf("lost %s", key)
				}
			}
			for _, name := range []string{waiting, previous, newest} {
				if tt.name == "no good backup yet" && name == newest {
					continue
				}
				if _, err := kube.Resource(backups).Namespace("velero").Get(t.Context(), name, metav1.GetOptions{}); err != nil {
					t.Fatalf("lost backup %s: %v", name, err)
				}
			}
		})
	}
}

// After a failed run Velero may finish the backup by itself, and the next run
// may try again. Both need the list that Velero dropped.
func TestRerunAfterFailure(t *testing.T) {
	pollInterval, pollLimit = time.Millisecond, 200*time.Millisecond
	w := healthy()
	w.velero = "fails"
	kube := w.client(t)
	open := func(context.Context, dynamic.Interface) (store, error) { return w.bucket, nil }
	now := func() time.Time { return w.now }
	if removed, err := removeExpired(t.Context(), kube, open, now); err == nil || len(removed) != 0 {
		t.Fatalf("got %v, %v; want a failure", removed, err)
	}
	w.find("ConfigMap", stuck+"-copy-info")
	w.find("ConfigMap", stuck+"-copies")
	w.find("Backup", stuck)["status"].(object)["phase"] = "Deleting"

	w.velero, w.now = "", w.now.Add(time.Hour)
	removed, err := removeExpired(t.Context(), kube, open, now)
	if err != nil || !slices.Equal(removed, []string{stuck, expired}) {
		t.Fatalf("got %v, %v; want both backups removed by the second run", removed, err)
	}
	for _, item := range w.objects {
		if item["kind"] == "ConfigMap" {
			t.Fatalf("left %v", item)
		}
	}
}

func TestUnpackableRange(t *testing.T) {
	for name, want := range map[string]bool{
		previous: false, stuck: true, "velero-daily-full-20261219021705": true, waiting: true, newest: false,
		"velero-daily-full-20261130021715": false, "velero-daily-full-20270109021700": false, "x" + stuck: false, stuck + "-1": false,
	} {
		if got := unpackable.MatchString(name); got != want {
			t.Errorf("%s: got %t, want %t", name, got, want)
		}
	}
}

func TestParseCredential(t *testing.T) {
	encode := func(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }
	id, key := strings.Repeat("i", 32), strings.Repeat("k", 64)
	gotID, gotKey, err := parseCredential(encode("[default]\naws_access_key_id=" + id + "\naws_secret_access_key = " + key + "\n"))
	if err != nil || gotID != id || gotKey != key {
		t.Fatalf("the credential was not read: %v", err)
	}
	for _, bad := range []string{"", "%", encode("[default]\naws_access_key_id=" + id), encode("aws_access_key_id=" + id + "\naws_secret_access_key=short")} {
		if _, _, err := parseCredential(bad); err == nil || strings.Contains(err.Error(), id) {
			t.Errorf("got %v for an incomplete credential", err)
		}
	}
}

func TestBucketStore(t *testing.T) {
	var deleted []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/platform-recovery" && query.Get("prefix") == "a/":
			writer.Header().Set("Content-Type", "application/xml")
			page := `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken><Contents><Key>a/1</Key></Contents></ListBucketResult>`
			if query.Get("continuation-token") == "next" {
				page = `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a/2</Key></Contents></ListBucketResult>`
			}
			_, _ = writer.Write([]byte(page))
		case r.Method == http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			writer.WriteHeader(http.StatusNoContent)
		default:
			writer.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	bucket := newBucketStore(server.URL, strings.Repeat("i", 32), strings.Repeat("k", 64))
	keys, err := bucket.list(t.Context(), "a/")
	if err != nil || !slices.Equal(keys, []string{"a/1", "a/2"}) {
		t.Fatalf("got %v, %v; want both pages", keys, err)
	}
	if _, err := bucket.list(t.Context(), "b/"); err == nil {
		t.Fatal("a refused listing passed as an empty one")
	}
	if err := bucket.remove(t.Context(), "a/1"); err != nil || !slices.Equal(deleted, []string{"/platform-recovery/a/1"}) {
		t.Fatalf("removed %v, %v", deleted, err)
	}
}
