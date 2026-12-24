package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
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
	second   = "velero-daily-full-20261210021727"
	last     = "velero-daily-full-20261223021710"
	newest   = "velero-daily-full-20261224021722"
	previous = "velero-daily-full-20261208021725"
	manual   = "before-upgrade-20261215"
)

var day = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

type object = map[string]any

// fakeStore maps object names to content. Nil content is one of Velero's own.
type fakeStore struct {
	objects  map[string][]byte
	stubborn bool // the archive cannot be replaced
	replaced []string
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

func (f *fakeStore) inspect(_ context.Context, key string) (exists, ours bool, err error) {
	content, exists := f.objects[key]
	return exists, content != nil, nil
}

func (f *fakeStore) replace(_ context.Context, key string, content []byte) error {
	f.replaced = append(f.replaced, key)
	if !f.stubborn {
		f.objects[key] = content
	}
	return nil
}

func folder(name string) string { return "velero-recovery/backups/" + name + "/" }

type world struct {
	objects []object
	bucket  *fakeStore
	now     time.Time
	velero  string // "", "fails", "keeps objects", "keeps records"
	refused int    // reads the API still refuses once a deletion was requested
	asked   bool
}

// healthy has three backups of the range, the last not expired, one at the earlier
// location, one made by hand and a good newest one.
func healthy() *world {
	w := &world{now: day, bucket: &fakeStore{objects: map[string][]byte{}}}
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
		second:   {"default", "Completed", "2026-12-24T02:17:27Z"},
		last:     {"default", "Completed", "2027-01-06T02:17:10Z"},
		previous: {"previous", "Completed", "2026-12-22T02:17:25Z"},
		manual:   {"default", "Completed", "2026-12-23T02:17:25Z"},
		newest:   {"default", "Completed", "2027-01-07T02:17:22Z"},
	} {
		w.objects = append(w.objects,
			object{
				"apiVersion": "velero.io/v1", "kind": "Backup",
				"metadata": object{"name": name, "namespace": "velero", "uid": "uid-" + name},
				"spec":     object{"storageLocation": facts[0], "snapshotMoveData": true},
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
			w.bucket.objects[folder(name)+file] = nil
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
		case r.Method == http.MethodPost && resource == "deletebackuprequests":
			var item object
			if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
				t.Errorf("decode: %v", err)
			}
			if index(item["metadata"].(object)["name"].(string)) >= 0 {
				refuse(http.StatusConflict, metav1.StatusReasonAlreadyExists)
				return
			}
			w.objects = append(w.objects, item)
			w.deleteBackup(t, item)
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
	if content, exists := w.bucket.objects[folder(name)+name+".tar.gz"]; exists {
		if got, want := unpack(t, content), map[string]string{name + "-copy": "snapshot-" + name}; !maps.Equal(got, want) {
			t.Errorf("Velero reads the volume copies %v, want %v", got, want)
		}
	}
	if w.velero == "fails" {
		// Velero drops the volume copy records even when it fails.
		w.objects = slices.DeleteFunc(w.objects, func(item object) bool {
			return item["kind"] == "DataUpload" && labelsOf(item)[backupLabel] == name
		})
		request["status"] = object{"phase": "Processed", "errors": []any{"error invoking delete item actions"}}
		return
	}
	w.objects = slices.DeleteFunc(w.objects, func(item object) bool {
		if w.velero == "keeps records" && item["kind"] == "DataUpload" {
			return false
		}
		return item["metadata"].(object)["name"] == name || labelsOf(item)[backupLabel] == name
	})
	if w.velero != "keeps objects" {
		maps.DeleteFunc(w.bucket.objects, func(key string, _ []byte) bool { return strings.HasPrefix(key, folder(name)) })
	}
}

// unpack reads an archive the way Velero does and returns each volume copy's
// snapshot.
func unpack(t *testing.T, content []byte) map[string]string {
	t.Helper()
	compressed, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		t.Errorf("read the archive: %v", err)
		return nil
	}
	copies := map[string]string{}
	for files := tar.NewReader(compressed); ; {
		header, err := files.Next()
		if errors.Is(err, io.EOF) {
			return copies
		}
		var upload object
		if err != nil || json.NewDecoder(files).Decode(&upload) != nil {
			t.Errorf("read the archive: %v", err)
			return nil
		}
		name, _ := strings.CutPrefix(header.Name, "resources/datauploads.velero.io/namespaces/velero/")
		name = strings.TrimSuffix(name, ".json")
		if upload["metadata"].(object)["name"] != name || upload["kind"] != "DataUpload" || header.Typeflag != tar.TypeReg {
			t.Errorf("unexpected archive entry %s", header.Name)
		}
		copies[name] = upload["status"].(object)["snapshotID"].(string)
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

func TestRemoveAll(t *testing.T) {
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
		{name: "every backup of the range goes, expired or not", want: []string{stuck, second, last}, touched: true},
		{
			name: "Velero removed the archive before it failed", want: []string{stuck, second, last}, touched: true,
			change: func(w *world) {
				delete(w.bucket.objects, folder(stuck)+stuck+".tar.gz")
				w.objects = slices.DeleteFunc(w.objects, func(item object) bool { return item["metadata"].(object)["name"] == stuck+"-copy" })
			},
		},
		{
			name: "a missing archive while volume copies remain", wantErr: "still records volume copies", touched: true,
			change: func(w *world) { delete(w.bucket.objects, folder(stuck)+stuck+".tar.gz") },
		},
		{name: "unmoved snapshots", change: set("Backup", stuck, false, "spec", "snapshotMoveData"), wantErr: "moved false"},
		{name: "none of the range is left", change: func(w *world) {
			w.objects = slices.DeleteFunc(w.objects, func(item object) bool {
				return item["kind"] == "Backup" && unpackable.MatchString(item["metadata"].(object)["name"].(string))
			})
		}},
		{name: "a backup of the range elsewhere stays", change: set("Backup", second, "previous", "spec", "storageLocation"), want: []string{stuck, last}, touched: true},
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
		{name: "an archive that cannot be replaced", change: func(w *world) { w.bucket.stubborn = true }, wantErr: "was not replaced", touched: true},
		{name: "Velero fails", change: func(w *world) { w.velero = "fails" }, wantErr: "the deletion failed", touched: true},
		{name: "reads fail while Velero works", change: func(w *world) { w.refused = 3 }, want: []string{stuck, second, last}, touched: true},
		{name: "objects are left", change: func(w *world) { w.velero = "keeps objects" }, wantErr: "3 objects of the backup are still", touched: true},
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
			removed, err := removeAll(t.Context(), kube,
				func(context.Context, dynamic.Interface) (store, error) { return w.bucket, nil }, func() time.Time { return w.now })
			if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got error %v, want %q", err, tt.wantErr)
			}
			if !slices.Equal(removed, tt.want) {
				t.Fatalf("removed %v, want %v", removed, tt.want)
			}
			if !tt.touched && !reflect.DeepEqual(before, w.bucket.objects) {
				t.Fatal("the bucket changed")
			}
			for _, key := range w.bucket.replaced {
				if key != folder(stuck)+stuck+".tar.gz" && key != folder(second)+second+".tar.gz" && key != folder(last)+last+".tar.gz" {
					t.Fatalf("replaced an object that is not the archive of a backup of the range: %s", key)
				}
			}
			for key := range before {
				if !strings.HasPrefix(key, folder(stuck)) && !strings.HasPrefix(key, folder(second)) && !strings.HasPrefix(key, folder(last)) {
					if _, kept := w.bucket.objects[key]; !kept {
						t.Fatalf("lost %s", key)
					}
				}
			}
			for _, name := range []string{manual, previous, newest} {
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

// Velero drops the volume copy records when a deletion fails. A second run, or
// Velero itself, must still find them in the archive.
func TestRerunAfterFailure(t *testing.T) {
	pollInterval, pollLimit = time.Millisecond, 200*time.Millisecond
	w := healthy()
	w.velero = "fails"
	kube := w.client(t)
	open := func(context.Context, dynamic.Interface) (store, error) { return w.bucket, nil }
	now := func() time.Time { return w.now }
	if removed, err := removeAll(t.Context(), kube, open, now); err == nil || len(removed) != 0 {
		t.Fatalf("got %v, %v; want a failure", removed, err)
	}
	if got := unpack(t, w.bucket.objects[folder(stuck)+stuck+".tar.gz"]); len(got) != 1 {
		t.Fatalf("the archive lost the volume copies: %v", got)
	}
	w.find("Backup", stuck)["status"].(object)["phase"] = "Deleting"

	w.velero, w.now = "", w.now.Add(time.Hour)
	removed, err := removeAll(t.Context(), kube, open, now)
	if err != nil || !slices.Equal(removed, []string{stuck, second, last}) {
		t.Fatalf("got %v, %v; want all three removed by the second run", removed, err)
	}
}

func TestUnpackableRange(t *testing.T) {
	for name, want := range map[string]bool{
		previous: false, stuck: true, "velero-daily-full-20261219021705": true, last: true, newest: false,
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
	marks := map[string]string{"/platform-recovery/a/theirs": ""}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		mark, exists := marks[r.URL.Path]
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/platform-recovery" && query.Get("prefix") == "a/":
			writer.Header().Set("Content-Type", "application/xml")
			page := `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken><Contents><Key>a/1</Key></Contents></ListBucketResult>`
			if query.Get("continuation-token") == "next" {
				page = `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a/2</Key></Contents></ListBucketResult>`
			}
			_, _ = writer.Write([]byte(page))
		case r.Method == http.MethodHead && exists:
			writer.Header().Set("X-Amz-Meta-Written-By", mark)
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/platform-recovery/a/"):
			writer.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			if content, err := io.ReadAll(r.Body); err != nil || string(content) != "content" {
				t.Errorf("stored %q, %v", content, err)
			}
			marks[r.URL.Path] = r.Header.Get("X-Amz-Meta-Written-By")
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
	if err := bucket.replace(t.Context(), "a/ours", []byte("content")); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string][2]bool{"a/theirs": {true, false}, "a/ours": {true, true}, "a/missing": {false, false}} {
		if exists, ours, err := bucket.inspect(t.Context(), key); err != nil || exists != want[0] || ours != want[1] {
			t.Errorf("%s: got %t, %t, %v; want %v", key, exists, ours, err, want)
		}
	}
	if _, _, err := bucket.inspect(t.Context(), "b/refused"); err == nil {
		t.Fatal("a refused object passed as a missing one")
	}
}
