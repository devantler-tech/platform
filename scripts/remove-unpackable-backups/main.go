// Command remove-unpackable-backups lets Velero delete the expired nightly
// backups it cannot unpack.
//
// The nightly backups of 9 to 23 December 2026 hold object names that do not
// fit a file name (platform#8304). Velero unpacks a backup before it deletes
// it, so these never go away after they expire. It skips that step only when
// the backup's archive is gone. What it reads from the archive is the list of
// volume copies to delete, so this hands Velero that list first, as the same
// ConfigMaps Velero itself would write. Then it removes the one archive object
// and asks Velero to delete the backup, which removes everything else.
//
// Velero drops that list even when a deletion fails, and would then finish the
// backup without its volume copies. So this keeps its own record of the list
// until the backup is completely gone, and tries again from that record.
//
// Only an expired backup from that fixed range is ever touched. This cannot be
// undone.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	veleroNamespace = "velero"
	location        = "default"
	// The reviewed backup location. The live one must match it.
	reviewedBucket = "platform-recovery"
	reviewedPrefix = "velero-recovery"
	credentialName = "velero-repo-credentials"
	backupLabel    = "velero.io/backup-name"
	uidLabel       = "velero.io/backup-uid"
	copyListLabel  = "velero.io/data-upload-snapshot-info"
	// This program's own record. Velero never selects it.
	recordLabel = "platform.devantler.tech/unpackable-backup"
	attempts    = 3
	// The first nightly backup made without the names that do not fit.
	firstGood = "velero-daily-full-20261224"
)

var (
	backups        = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	restores       = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "restores"}
	deleteRequests = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "deletebackuprequests"}
	locations      = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backupstoragelocations"}
	dataUploads    = schema.GroupVersionResource{Group: "velero.io", Version: "v2alpha1", Resource: "datauploads"}
	configMaps     = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	secrets        = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

	nightly = regexp.MustCompile(`^velero-daily-full-[0-9]{14}$`)
	// 9 to 23 December 2026: the only backups this may remove.
	unpackable = regexp.MustCompile(`^velero-daily-full-202612(09|1[0-9]|2[0-3])[0-9]{6}$`)

	settled = map[string]bool{"Completed": true, "PartiallyFailed": true, "Failed": true, "FailedValidation": true}

	pollInterval = 5 * time.Second
	pollLimit    = 15 * time.Minute
)

// store is the backup location's bucket.
type store interface {
	list(ctx context.Context, prefix string) ([]string, error)
	remove(ctx context.Context, key string) error
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "expired" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected remove-unpackable-backups workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	signalled, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signalled, 45*time.Minute)
	defer cancel()
	removed, err := removeExpired(ctx, kube, openStore, func() time.Time { return time.Now().UTC() })
	fmt.Printf("REMOVED=%d %s\n", len(removed), strings.Join(removed, " "))
	if err != nil {
		return err
	}
	fmt.Println("UNPACKABLE_BACKUPS_REMOVAL=COMPLETE")
	return nil
}

type opener func(ctx context.Context, kube dynamic.Interface) (store, error)

// removeExpired removes every expired backup of the fixed range, oldest first,
// and returns the names that are gone. It stops at the first problem.
func removeExpired(ctx context.Context, kube dynamic.Interface, open opener, now func() time.Time) ([]string, error) {
	expired, err := preflight(ctx, kube, now())
	if err != nil {
		return nil, err
	}
	if err := requireNoOrphanedRecord(ctx, kube); err != nil {
		return nil, err
	}
	if len(expired) == 0 {
		return nil, nil
	}
	bucket, err := open(ctx, kube)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, backup := range expired {
		// Conditions can change while an earlier backup is removed.
		current, err := preflight(ctx, kube, now())
		if err != nil {
			return removed, err
		}
		if !slices.ContainsFunc(current, func(other *unstructured.Unstructured) bool {
			return other.GetName() == backup.GetName() && other.GetUID() == backup.GetUID()
		}) {
			return removed, fmt.Errorf("backup %s changed during the run", backup.GetName())
		}
		if err := remove(ctx, kube, bucket, backup, now()); err != nil {
			return removed, fmt.Errorf("remove %s: %w", backup.GetName(), err)
		}
		removed = append(removed, backup.GetName())
	}
	return removed, nil
}

// preflight returns the expired backups of the fixed range, oldest first, once
// nothing else runs and a newer nightly backup stands ready.
func preflight(ctx context.Context, kube dynamic.Interface, now time.Time) ([]*unstructured.Unstructured, error) {
	if minute := now.Hour()*60 + now.Minute(); minute >= 90 && minute <= 345 {
		return nil, errors.New("refused between 01:30 and 05:45 UTC, while the nightly backups run")
	}
	if err := requireLocation(ctx, kube); err != nil {
		return nil, err
	}
	running, err := kube.Resource(restores).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the restores: %w", err)
	}
	for i := range running.Items {
		if !settled[text(&running.Items[i], "status", "phase")] {
			return nil, fmt.Errorf("restore %s has not settled", running.Items[i].GetName())
		}
	}
	requests, err := kube.Resource(deleteRequests).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the deletion requests: %w", err)
	}
	for i := range requests.Items {
		if text(&requests.Items[i], "status", "phase") != "Processed" {
			return nil, fmt.Errorf("deletion request %s has not settled", requests.Items[i].GetName())
		}
	}

	list, err := kube.Resource(backups).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the backups: %w", err)
	}
	var newest *unstructured.Unstructured
	var expired []*unstructured.Unstructured
	for i := range list.Items {
		item := &list.Items[i]
		name, phase := item.GetName(), text(item, "status", "phase")
		candidate := unpackable.MatchString(name) && text(item, "spec", "storageLocation") == location
		// A backup of the range whose deletion failed stays in Deleting.
		if !settled[phase] && (!candidate || phase != "Deleting") {
			return nil, fmt.Errorf("backup %s has not settled", name)
		}
		// The name ends in the start time, so the names sort by age.
		if nightly.MatchString(name) && (newest == nil || name > newest.GetName()) {
			newest = item
		}
		if !candidate {
			continue
		}
		expires, err := time.Parse(time.RFC3339, text(item, "status", "expiration"))
		if err != nil {
			return nil, fmt.Errorf("read when backup %s expires: %w", name, err)
		}
		if expires.Before(now) {
			expired = append(expired, item)
		}
	}
	if newest == nil || newest.GetName() < firstGood || newest.GetDeletionTimestamp() != nil ||
		text(newest, "status", "phase") != "Completed" || text(newest, "spec", "storageLocation") != location {
		return nil, errors.New("the newest nightly backup is not a Completed one made since 24 December")
	}
	started, err := time.Parse(time.RFC3339, text(newest, "status", "startTimestamp"))
	if err != nil || now.Sub(started) > 26*time.Hour {
		return nil, errors.New("the newest nightly backup is older than 26 hours")
	}
	slices.SortFunc(expired, func(a, b *unstructured.Unstructured) int { return strings.Compare(a.GetName(), b.GetName()) })
	return expired, nil
}

func requireLocation(ctx context.Context, kube dynamic.Interface) error {
	live, err := kube.Resource(locations).Namespace(veleroNamespace).Get(ctx, location, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the backup location: %w", err)
	}
	if text(live, "spec", "objectStorage", "bucket") != reviewedBucket ||
		text(live, "spec", "objectStorage", "prefix") != reviewedPrefix ||
		text(live, "spec", "credential", "name") != credentialName ||
		text(live, "spec", "credential", "key") != "cloud" ||
		text(live, "spec", "accessMode") == "ReadOnly" || text(live, "status", "phase") != "Available" {
		return errors.New("the backup location is not the reviewed one, writable and Available")
	}
	return nil
}

func remove(ctx context.Context, kube dynamic.Interface, bucket store, backup *unstructured.Unstructured, now time.Time) error {
	name := backup.GetName()
	folder := reviewedPrefix + "/backups/" + name + "/"
	archive := folder + name + ".tar.gz"

	lists, err := recordedLists(ctx, kube, backup)
	if err != nil {
		return err
	}
	// The metadata object must be listed: an empty answer never counts as an
	// archive that is already gone.
	objects, err := bucket.list(ctx, folder)
	if err != nil {
		return fmt.Errorf("list the backup's objects: %w", err)
	}
	if !slices.Contains(objects, folder+"velero-backup.json") {
		return errors.New("the backup's metadata is not in the bucket")
	}
	if err := handOver(ctx, kube, lists); err != nil {
		return err
	}
	if slices.Contains(objects, archive) {
		if err := bucket.remove(ctx, archive); err != nil {
			return fmt.Errorf("remove the archive: %w", err)
		}
		if objects, err = bucket.list(ctx, folder); err != nil {
			return fmt.Errorf("list the backup's objects again: %w", err)
		}
		if slices.Contains(objects, archive) {
			return errors.New("the archive is still in the bucket")
		}
	}
	for attempt := 1; ; attempt++ {
		err = requestDeletion(ctx, kube, backup, fmt.Sprintf("%s-%d-%d", name, now.Unix(), attempt))
		if err == nil {
			break
		}
		// Velero has dropped the list by now, and retries by itself later. Give
		// it back at once, even when this run is being cancelled.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		err = errors.Join(err, handOver(cleanup, kube, lists))
		cancel()
		if attempt == attempts || ctx.Err() != nil {
			return err
		}
	}
	if err := requireGone(ctx, kube, bucket, name, folder); err != nil {
		return err
	}
	if err := kube.Resource(configMaps).Namespace(veleroNamespace).Delete(ctx, recordName(name), metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("remove the record of the volume copies: %w", err)
	}
	return nil
}

func recordName(backup string) string { return backup + "-copies" }

// recordedLists returns the backup's volume copies from this program's record,
// which it writes first when there is none.
func recordedLists(ctx context.Context, kube dynamic.Interface, backup *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	client := kube.Resource(configMaps).Namespace(veleroNamespace)
	name, uid := backup.GetName(), string(backup.GetUID())
	found, err := client.Get(ctx, recordName(name), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		lists, err := copyLists(ctx, kube, backup)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(lists)
		if err != nil {
			return nil, err
		}
		_, err = client.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name": recordName(name), "namespace": veleroNamespace, "labels": map[string]any{recordLabel: name},
			},
			"data": map[string]any{"uid": uid, "lists": string(content)},
		}}, metav1.CreateOptions{})
		if err != nil {
			return nil, fmt.Errorf("record the volume copies: %w", err)
		}
		return lists, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the record of the volume copies: %w", err)
	}
	var lists []*unstructured.Unstructured
	if text(found, "data", "uid") != uid || found.GetLabels()[recordLabel] != name ||
		json.Unmarshal([]byte(text(found, "data", "lists")), &lists) != nil {
		return nil, errors.New("the record of the volume copies does not belong to this backup")
	}
	return lists, nil
}

// requireNoOrphanedRecord refuses when a backup is gone and its record is not:
// an interrupted run never confirmed that its volume copies went too. The record
// still names them, so a person can check.
func requireNoOrphanedRecord(ctx context.Context, kube dynamic.Interface) error {
	records, err := kube.Resource(configMaps).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: recordLabel})
	if err != nil {
		return fmt.Errorf("list the records of volume copies: %w", err)
	}
	for i := range records.Items {
		name := records.Items[i].GetLabels()[recordLabel]
		_, err := kube.Resource(backups).Namespace(veleroNamespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("backup %s is gone, but nothing confirmed that its volume copies are; check the ones named in ConfigMap %s",
				name, records.Items[i].GetName())
		}
		if err != nil {
			return fmt.Errorf("read backup %s: %w", name, err)
		}
	}
	return nil
}

func handOver(ctx context.Context, kube dynamic.Interface, lists []*unstructured.Unstructured) error {
	for _, list := range lists {
		if err := ensure(ctx, kube, list); err != nil {
			return err
		}
	}
	return nil
}

// copyLists builds the ConfigMaps that tell Velero which volume copies the
// backup holds. They match what Velero 1.18.5 writes from the archive.
func copyLists(ctx context.Context, kube dynamic.Interface, backup *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	name := backup.GetName()
	uploads, err := kube.Resource(dataUploads).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: backupLabel + "=" + name})
	if err != nil {
		return nil, fmt.Errorf("list the volume copies: %w", err)
	}
	attempted, _, _ := unstructured.NestedInt64(backup.Object, "status", "backupItemOperationsAttempted")
	if int64(len(uploads.Items)) != attempted {
		return nil, fmt.Errorf("the cluster records %d volume copies and the backup %d", len(uploads.Items), attempted)
	}
	var lists []*unstructured.Unstructured
	for i := range uploads.Items {
		upload := &uploads.Items[i]
		snapshot, namespace, claim := text(upload, "status", "snapshotID"), text(upload, "spec", "sourceNamespace"), text(upload, "spec", "sourcePVC")
		mover := text(upload, "spec", "datamover")
		if text(upload, "status", "phase") != "Completed" || snapshot == "" || namespace == "" || claim == "" ||
			text(upload, "spec", "backupStorageLocation") != location || (mover != "" && mover != "velero") {
			return nil, fmt.Errorf("volume copy %s is not a complete Velero copy at the backup location", upload.GetName())
		}
		lists = append(lists, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      upload.GetName() + "-info",
				"namespace": veleroNamespace,
				"labels":    map[string]any{backupLabel: name, copyListLabel: "true"},
			},
			"data": map[string]any{
				"volumeNamespace":       namespace,
				"backupStorageLocation": location,
				"snapshotID":            snapshot,
				"repositoryType":        "kopia",
				"source":                namespace + "/" + claim,
				"uploaderType":          "kopia",
				"repoIdentifier":        "",
			},
		}})
	}
	return lists, nil
}

// ensure creates a ConfigMap, or accepts the same one from an earlier run.
func ensure(ctx context.Context, kube dynamic.Interface, want *unstructured.Unstructured) error {
	client := kube.Resource(configMaps).Namespace(veleroNamespace)
	_, err := client.Create(ctx, want, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("record volume copy %s: %w", want.GetName(), err)
	}
	found, err := client.Get(ctx, want.GetName(), metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the record of volume copy %s: %w", want.GetName(), err)
	}
	if !reflect.DeepEqual(found.Object["data"], want.Object["data"]) || !reflect.DeepEqual(found.GetLabels(), want.GetLabels()) {
		return fmt.Errorf("a different record of volume copy %s exists", want.GetName())
	}
	return nil
}

func requestDeletion(ctx context.Context, kube dynamic.Interface, backup *unstructured.Unstructured, requestName string) error {
	name, uid := backup.GetName(), string(backup.GetUID())
	client := kube.Resource(deleteRequests).Namespace(veleroNamespace)
	_, err := client.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1",
		"kind":       "DeleteBackupRequest",
		"metadata": map[string]any{
			"name":      requestName,
			"namespace": veleroNamespace,
			"labels":    map[string]any{backupLabel: name, uidLabel: uid},
		},
		"spec": map[string]any{"backupName": name},
	}}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("request the deletion: %w", err)
	}
	waiting, cancel := context.WithTimeout(ctx, pollLimit)
	defer cancel()
	// A failed read is not a failed deletion: Velero carries on, so keep waiting.
	var unread error
	err = wait.PollUntilContextCancel(waiting, pollInterval, true, func(ctx context.Context) (bool, error) {
		_, err := kube.Resource(backups).Namespace(veleroNamespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if unread = err; err != nil {
			return false, nil
		}
		current, err := client.Get(ctx, requestName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil // Velero removes the request right after the backup.
		}
		if unread = err; err != nil {
			return false, nil
		}
		if problems, _, _ := unstructured.NestedStringSlice(current.Object, "status", "errors"); len(problems) > 0 {
			return false, fmt.Errorf("the deletion failed: %s", strings.Join(problems, "; "))
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("wait for the deletion: %w", errors.Join(err, unread))
	}
	return nil
}

func requireGone(ctx context.Context, kube dynamic.Interface, bucket store, name, folder string) error {
	objects, err := bucket.list(ctx, folder)
	if err != nil {
		return fmt.Errorf("list the backup's objects after the deletion: %w", err)
	}
	if len(objects) != 0 {
		return fmt.Errorf("%d objects of the backup are still in the bucket", len(objects))
	}
	for _, resource := range []schema.GroupVersionResource{dataUploads, configMaps} {
		left, err := kube.Resource(resource).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: backupLabel + "=" + name})
		if err != nil {
			return fmt.Errorf("list the leftover %s: %w", resource.Resource, err)
		}
		if len(left.Items) != 0 {
			return fmt.Errorf("%d %s of the backup are left", len(left.Items), resource.Resource)
		}
	}
	return nil
}

func text(object *unstructured.Unstructured, fields ...string) string {
	value, _, _ := unstructured.NestedString(object.Object, fields...)
	return value
}
