// Command remove-unpackable-backups lets Velero delete the expired nightly
// backups it cannot unpack.
//
// The nightly backups of 9 to 23 December 2026 hold object names that do not
// fit a file name (platform#8304). Velero unpacks a backup before it deletes
// it, so these never go away after they expire. All it needs from the archive
// is the backup's DataUploads, which name the volume copies to delete. So this
// replaces the archive with a small one that holds only those, and asks Velero
// to delete the backup. Velero reads that archive again on every attempt, so an
// interrupted or failed deletion can always be repeated, by this or by Velero.
// The old archive is never downloaded.
//
// Only an expired backup from that fixed range is ever touched. This cannot be
// undone.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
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
	// inspect tells whether an object exists and whether this program wrote it.
	inspect(ctx context.Context, key string) (exists, ours bool, err error)
	replace(ctx context.Context, key string, content []byte) error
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

	exists, ours, err := bucket.inspect(ctx, archive)
	if err != nil {
		return fmt.Errorf("inspect the archive: %w", err)
	}
	uploads, err := kube.Resource(dataUploads).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{LabelSelector: backupLabel + "=" + name})
	if err != nil {
		return fmt.Errorf("list the volume copies: %w", err)
	}
	switch {
	case exists && !ours:
		content, err := copiesArchive(backup, uploads.Items)
		if err != nil {
			return err
		}
		if err := bucket.replace(ctx, archive, content); err != nil {
			return fmt.Errorf("replace the archive: %w", err)
		}
		if exists, ours, err = bucket.inspect(ctx, archive); err != nil || !exists || !ours {
			return errors.Join(errors.New("the archive was not replaced"), err)
		}
	case !exists && len(uploads.Items) != 0:
		// Velero removes the objects only after the volume copies.
		return errors.New("the archive is gone, but the cluster still records volume copies")
	}
	if err := requestDeletion(ctx, kube, backup, now); err != nil {
		return err
	}
	return requireGone(ctx, kube, bucket, name, folder)
}

// copiesArchive builds a backup archive that holds only the backup's volume
// copies, once they are complete.
func copiesArchive(backup *unstructured.Unstructured, uploads []unstructured.Unstructured) ([]byte, error) {
	attempted, _, _ := unstructured.NestedInt64(backup.Object, "status", "backupItemOperationsAttempted")
	moved, _, _ := unstructured.NestedBool(backup.Object, "spec", "snapshotMoveData")
	if int64(len(uploads)) != attempted || !moved {
		return nil, fmt.Errorf("the cluster records %d volume copies and the backup %d, moved %t", len(uploads), attempted, moved)
	}
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	files := tar.NewWriter(compressed)
	for i := range uploads {
		upload := &uploads[i]
		mover := text(upload, "spec", "datamover")
		if text(upload, "status", "phase") != "Completed" || text(upload, "status", "snapshotID") == "" ||
			text(upload, "spec", "sourceNamespace") == "" || text(upload, "spec", "sourcePVC") == "" ||
			text(upload, "spec", "backupStorageLocation") != location || (mover != "" && mover != "velero") {
			return nil, fmt.Errorf("volume copy %s is not a complete Velero copy at the backup location", upload.GetName())
		}
		content, err := upload.MarshalJSON()
		if err != nil {
			return nil, err
		}
		if err := files.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(content)),
			Name: "resources/datauploads.velero.io/namespaces/" + veleroNamespace + "/" + upload.GetName() + ".json",
		}); err != nil {
			return nil, err
		}
		if _, err := files.Write(content); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(files.Close(), compressed.Close()); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func requestDeletion(ctx context.Context, kube dynamic.Interface, backup *unstructured.Unstructured, now time.Time) error {
	name, uid := backup.GetName(), string(backup.GetUID())
	requestName := fmt.Sprintf("%s-%d", name, now.Unix())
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
