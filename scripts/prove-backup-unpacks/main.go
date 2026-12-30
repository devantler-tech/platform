// Command prove-backup-unpacks shows whether Velero can unpack the newest nightly backup.
//
// Velero writes every object of a backup to a file before it restores any of
// them, so an object name that does not fit a file name stops the whole
// restore (platform#8304). This asks for a restore of a namespace that does not
// exist: Velero unpacks everything, matches nothing and changes nothing. It still
// counts the backup's own volume copy records, which it reads but never creates.
// The temporary Restore is removed afterwards.
//
// The second mode, restore, shows that a backup gives the data back: see restore.go.
// The third, databases, shows it for the databases in the nightly file copy: see databases.go.
package main

import (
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
	// No namespace may ever have this name: it is what keeps the restore empty.
	absentNamespace = "backup-unpack-proof-absent"
	proofPrefix     = "backup-unpack-proof-"
	proofLabel      = "platform.devantler.tech/backup-unpack-proof"
)

var (
	backups     = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	restores    = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "restores"}
	dataUploads = schema.GroupVersionResource{Group: "velero.io", Version: "v2alpha1", Resource: "datauploads"}
	namespaces  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

	nightly = regexp.MustCompile(`^velero-daily-full-[0-9]{14}$`)

	// Deleting counts as settled: a backup that cannot unpack stays in it.
	settledBackup  = map[string]bool{"Completed": true, "PartiallyFailed": true, "Failed": true, "FailedValidation": true, "Deleting": true}
	settledRestore = map[string]bool{"Completed": true, "PartiallyFailed": true, "Failed": true, "FailedValidation": true}

	pollInterval = 5 * time.Second
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || !slices.Contains([]string{"newest", "restore", "databases"}, os.Args[1]) || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected prove-backup-unpacks, prove-backup-restores or prove-database-backups workflow")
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
	// A cancelled workflow signals this program; it must still remove its restore.
	signalled, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	limit := 18 * time.Minute
	if os.Args[1] == "databases" {
		limit = 40 * time.Minute
	}
	ctx, cancel := context.WithTimeout(signalled, limit)
	defer cancel()
	if os.Args[1] == "databases" {
		return proveDatabases(ctx, kube, time.Now().UTC())
	}
	if os.Args[1] == "restore" {
		if err := proveRestore(ctx, kube, time.Now().UTC()); err != nil {
			return err
		}
		fmt.Println("BACKUP_RESTORES=yes")
		return nil
	}
	backup, err := prove(ctx, kube, time.Now().UTC())
	if err != nil {
		return err
	}
	fmt.Printf("BACKUP_UNPACKS=yes backup=%s\n", backup)
	return nil
}

func prove(ctx context.Context, kube dynamic.Interface, now time.Time) (backup string, err error) {
	if err := outsideNightlyWindow(now); err != nil {
		return "", err
	}
	backup, err = preflight(ctx, kube)
	if err != nil {
		return "", err
	}

	records, err := volumeRecords(ctx, kube, backup)
	if err != nil {
		return "", err
	}

	client := kube.Resource(restores).Namespace(veleroNamespace)
	created, err := client.Create(ctx, proof(backup, now), metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("create the proof restore: %w", err)
	}
	defer func() { err = errors.Join(err, remove(ctx, kube, created)) }()

	return backup, observe(ctx, kube, created, records)
}

func outsideNightlyWindow(now time.Time) error {
	if minute := now.Hour()*60 + now.Minute(); minute >= 90 && minute <= 345 {
		return errors.New("refused between 01:30 and 05:45 UTC, while the nightly backups run")
	}
	return nil
}

// volumeRecords counts the DataUploads of a backup, one for each volume copied
// from a snapshot. Velero processes them in every restore, whatever the restore
// selects: it counts each one as restored and then skips creating it.
func volumeRecords(ctx context.Context, kube dynamic.Interface, backup string) (int64, error) {
	list, err := kube.Resource(dataUploads).Namespace(veleroNamespace).List(ctx,
		metav1.ListOptions{LabelSelector: "velero.io/backup-name=" + backup})
	if err != nil {
		return 0, fmt.Errorf("count the volume copy records of %s: %w", backup, err)
	}
	return int64(len(list.Items)), nil
}

// preflight returns the newest nightly backup once nothing else is running. The
// newest one must itself be usable: an older one never stands in for it.
func preflight(ctx context.Context, kube dynamic.Interface) (string, error) {
	_, err := kube.Resource(namespaces).Get(ctx, absentNamespace, metav1.GetOptions{})
	if err == nil {
		return "", fmt.Errorf("namespace %s exists, so the restore would not be empty", absentNamespace)
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("confirm that the proof namespace is absent: %w", err)
	}
	nightlies, err := settledNightlies(ctx, kube)
	if err != nil {
		return "", err
	}
	if len(nightlies) == 0 {
		return "", errors.New("there is no nightly backup")
	}
	// The name ends in the start time, so the names sort by age.
	newest := slices.MaxFunc(nightlies, func(a, b unstructured.Unstructured) int {
		return strings.Compare(a.GetName(), b.GetName())
	})
	location, _, err := unstructured.NestedString(newest.Object, "spec", "storageLocation")
	if err != nil || location != "default" || phase(&newest) != "Completed" || newest.GetDeletionTimestamp() != nil {
		return "", fmt.Errorf("the newest nightly backup %s is not Completed at the default location", newest.GetName())
	}
	return newest.GetName(), nil
}

// settledNightlies returns the nightly backups, and refuses while any backup or
// restore is still running.
func settledNightlies(ctx context.Context, kube dynamic.Interface) ([]unstructured.Unstructured, error) {
	var nightlies []unstructured.Unstructured
	for _, check := range []struct {
		resource schema.GroupVersionResource
		settled  map[string]bool
	}{{backups, settledBackup}, {restores, settledRestore}} {
		list, err := kube.Resource(check.resource).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", check.resource.Resource, err)
		}
		for _, item := range list.Items {
			if !check.settled[phase(&item)] {
				return nil, fmt.Errorf("%s %s has not settled", check.resource.Resource, item.GetName())
			}
			if check.resource == backups && nightly.MatchString(item.GetName()) {
				nightlies = append(nightlies, item)
			}
		}
	}
	return nightlies, nil
}

func proof(backup string, now time.Time) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1",
		"kind":       "Restore",
		"metadata": map[string]any{
			"name":      fmt.Sprintf("%s%d", proofPrefix, now.Unix()),
			"namespace": veleroNamespace,
			"labels":    map[string]any{proofLabel: "true"},
		},
		"spec": map[string]any{
			"backupName":              backup,
			"includedNamespaces":      []any{absentNamespace},
			"includedResources":       []any{"configmaps"},
			"includeClusterResources": false,
			"restorePVs":              false,
			"existingResourcePolicy":  "none",
		},
	}}
}

func observe(ctx context.Context, kube dynamic.Interface, created *unstructured.Unstructured, records int64) error {
	waiting, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	var last *unstructured.Unstructured
	err := wait.PollUntilContextCancel(waiting, pollInterval, true, func(ctx context.Context) (bool, error) {
		current, err := kube.Resource(restores).Namespace(veleroNamespace).Get(ctx, created.GetName(), metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if current.GetUID() != created.GetUID() {
			return false, errors.New("the proof restore was replaced")
		}
		last = current
		return settledRestore[phase(current)], nil
	})
	if err != nil {
		return fmt.Errorf("wait for the proof restore: %w", err)
	}
	status, _, _ := unstructured.NestedMap(last.Object, "status")
	number := func(fields ...string) int64 {
		value, _, _ := unstructured.NestedInt64(status, fields...)
		return value
	}
	failed, warned := number("errors"), number("warnings")
	restored := number("progress", "itemsRestored")
	reason, _, _ := unstructured.NestedString(status, "failureReason")
	invalid, _, _ := unstructured.NestedStringSlice(status, "validationErrors")
	fmt.Printf("restore=%s phase=%s errors=%d warnings=%d restored=%d records=%d reason=%q validation=%q\n",
		last.GetName(), phase(last), failed, warned, restored, records, reason, invalid)
	if restored > records {
		return errors.New("the proof restore restored an object")
	}
	// An empty backup only warns, so a warning is not a proof either.
	if phase(last) != "Completed" || failed != 0 || warned != 0 {
		return errors.New("the backup did not unpack cleanly; the Velero log names the cause")
	}
	if restored != records {
		return errors.New("the backup does not hold all of its volume copy records")
	}
	return nil
}

// remove deletes only the restore this run created. Velero's finalizer then
// removes the restore's own log and result files from the backup location.
func remove(ctx context.Context, kube dynamic.Interface, created *unstructured.Unstructured) error {
	// The caller's time may be used up; the cleanup still has to happen.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	client := kube.Resource(restores).Namespace(veleroNamespace)
	uid := created.GetUID()
	err := client.Delete(cleanup, created.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove the proof restore %s: %w", created.GetName(), err)
	}
	err = wait.PollUntilContextCancel(cleanup, pollInterval, true, func(ctx context.Context) (bool, error) {
		_, err := client.Get(ctx, created.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return fmt.Errorf("the proof restore %s is still present: %w", created.GetName(), err)
	}
	return nil
}

func phase(object *unstructured.Unstructured) string {
	value, _, _ := unstructured.NestedString(object.Object, "status", "phase")
	return value
}
