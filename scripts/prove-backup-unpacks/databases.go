package main

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const (
	databaseNamespace = "backup-database-proof"
	databaseValue     = "database" // of the proof label
	databaseName      = "database" // the pod, its container, the policy and the download
	databaseVolume    = "pgdata"
	postgresUser      = int64(26)
)

var (
	clusters      = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	dataDownloads = schema.GroupVersionResource{Group: "velero.io", Version: "v2alpha1", Resource: "datadownloads"}
	policies      = schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}

	//go:embed check-database.sh
	checkDatabase string

	postgresImage = regexp.MustCompile(`^ghcr\.io/cloudnative-pg/postgresql:[a-z0-9.-]+(@sha256:[a-f0-9]{64})?$`)
	plainName     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

	// The databases whose nightly file copy, taken while they run, this proves.
	provenDatabases = []databaseCluster{{"kagent", "kagent-db"}, {"ate-system", "substrate-db"}}

	copyTimeout     = 10 * time.Minute
	databaseTimeout = 10 * time.Minute
)

type databaseCluster struct{ namespace, name string }

// databaseCopy is one member's files in the backup, and what is needed to start them.
type databaseCopy struct {
	databaseCluster
	claim, snapshot, image, database, size string
}

// proveDatabases shows that the newest nightly backup gives databases back that
// start, are whole in their structure and can be read. The files are copied while
// PostgreSQL writes, so it cannot show that the newest changes are in all of them.
// For each one it restores the files of one member to a new volume in a closed
// namespace, starts PostgreSQL on them, and checks every table and B-tree index
// and reads every value. The next member is tried only if one does not pass, because
// a recovery can also choose between them. Everything is removed afterwards.
func proveDatabases(ctx context.Context, kube dynamic.Interface, now time.Time) (err error) {
	if err := outsideNightlyWindow(now); err != nil {
		return err
	}
	backup, err := preflight(ctx, kube)
	if err != nil {
		return err
	}
	members := make([][]databaseCopy, len(provenDatabases))
	for i, cluster := range provenDatabases {
		if members[i], err = databaseCopies(ctx, kube, backup, cluster); err != nil {
			return err
		}
	}
	// A database that does not pass says nothing about the next one, but a proof
	// that could not be cleared away stops the run.
	var failures []error
	for i, cluster := range provenDatabases {
		if err := sweepDatabases(ctx, kube); err != nil {
			return errors.Join(append(failures, fmt.Errorf("clear an earlier proof: %w", err))...)
		}
		if err := proveOneOf(ctx, kube, members[i]); err != nil {
			failures = append(failures, fmt.Errorf("%s is not proven: %w", cluster.name, err))
			continue
		}
		fmt.Printf("DATABASE_RESTORES=yes database=%s backup=%s\n", cluster.name, backup)
	}
	return errors.Join(failures...)
}

func proveOneOf(ctx context.Context, kube dynamic.Interface, copies []databaseCopy) error {
	var failures []error
	for _, candidate := range copies {
		err := candidate.restoreAndCheck(ctx, kube)
		// The caller's time may be used up; the cleanup still has to happen.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		left := sweepDatabases(cleanup, kube)
		cancel()
		if left != nil {
			return errors.Join(append(failures, err, left)...)
		}
		if err == nil {
			return nil
		}
		failures = append(failures, err)
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(failures...)
}

// databaseCopies lists the completed copies of a database's members in a backup.
func databaseCopies(ctx context.Context, kube dynamic.Interface, backup string, cluster databaseCluster) ([]databaseCopy, error) {
	live, err := kube.Resource(clusters).Namespace(cluster.namespace).Get(ctx, cluster.name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read database %s: %w", cluster.name, err)
	}
	image, _, _ := unstructured.NestedString(live.Object, "spec", "imageName")
	database, _, _ := unstructured.NestedString(live.Object, "spec", "bootstrap", "initdb", "database")
	size, _, _ := unstructured.NestedString(live.Object, "spec", "storage", "size")
	if !postgresImage.MatchString(image) || !plainName.MatchString(database) || size == "" {
		return nil, fmt.Errorf("database %s does not name its image, database and size as expected", cluster.name)
	}
	list, err := kube.Resource(podVolumeBackups).Namespace(veleroNamespace).List(ctx,
		metav1.ListOptions{LabelSelector: "velero.io/backup-name=" + backup})
	if err != nil {
		return nil, fmt.Errorf("list the volume copies of %s: %w", backup, err)
	}
	var copies []databaseCopy
	for _, item := range list.Items {
		field := func(fields ...string) string {
			value, _, _ := unstructured.NestedString(item.Object, fields...)
			return value
		}
		claim := item.GetAnnotations()["velero.io/pvc-name"]
		if field("spec", "pod", "namespace") != cluster.namespace || field("spec", "volume") != databaseVolume ||
			!strings.HasPrefix(claim, cluster.name+"-") || phase(&item) != "Completed" ||
			field("spec", "uploaderType") != "kopia" || field("status", "snapshotID") == "" {
			continue
		}
		copies = append(copies, databaseCopy{cluster, claim, field("status", "snapshotID"), image, database, size})
	}
	if len(copies) == 0 {
		return nil, fmt.Errorf("%s holds no completed copy of %s", backup, cluster.name)
	}
	slices.SortFunc(copies, func(a, b databaseCopy) int { return cmp.Compare(a.claim, b.claim) })
	return copies, nil
}

func (c databaseCopy) restoreAndCheck(ctx context.Context, kube dynamic.Interface) error {
	for _, step := range []struct {
		resource schema.GroupVersionResource
		space    string
		object   map[string]any
	}{
		{namespaces, "", databaseSpace()},
		{policies, databaseNamespace, closedPolicy()},
		{claims, databaseNamespace, c.targetClaim()},
		{pods, databaseNamespace, c.checkPod()},
		{dataDownloads, veleroNamespace, c.download()},
	} {
		_, err := kube.Resource(step.resource).Namespace(step.space).Create(ctx, &unstructured.Unstructured{Object: step.object}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create %s for the proof: %w", step.resource.Resource, err)
		}
	}
	copied, err := waitFor(ctx, kube, dataDownloads, veleroNamespace, databaseNamespace, copyTimeout, func(current *unstructured.Unstructured) (bool, error) {
		switch phase(current) {
		case "Completed":
			return true, nil
		case "Failed", "Canceled":
			return false, errors.New("the files could not be copied")
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	total, _, _ := unstructured.NestedInt64(copied.Object, "status", "progress", "totalBytes")
	done, _, _ := unstructured.NestedInt64(copied.Object, "status", "progress", "bytesDone")
	if total == 0 || total != done {
		return errors.New("not every byte was copied")
	}
	_, err = waitFor(ctx, kube, pods, databaseNamespace, databaseName, databaseTimeout, checkPassed)
	return err
}

// checkPassed names the step of check-database.sh that failed. What PostgreSQL
// said about it stays in the cluster's logs.
func checkPassed(pod *unstructured.Unstructured) (bool, error) {
	if phase(pod) != "Failed" {
		return phase(pod) == "Succeeded", nil
	}
	statuses, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
	for _, status := range statuses {
		if entry, ok := status.(map[string]any); ok {
			if code, found, _ := unstructured.NestedInt64(entry, "state", "terminated", "exitCode"); found {
				return false, fmt.Errorf("the check of the restored database stopped with code %d", code)
			}
		}
	}
	return false, errors.New("the check of the restored database failed")
}

// sweepDatabases removes everything this proof has made, now or in an earlier
// run, and waits until it is gone. Velero ends a running copy when it is deleted.
func sweepDatabases(ctx context.Context, kube dynamic.Interface) error {
	var failures []error
	read := true
	for _, object := range []struct {
		resource    schema.GroupVersionResource
		space, name string
	}{{dataDownloads, veleroNamespace, databaseNamespace}, {namespaces, "", databaseNamespace}} {
		client := kube.Resource(object.resource).Namespace(object.space)
		found, err := client.Get(ctx, object.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			// The rest must still go: it may hold restored data.
			read = false
			failures = append(failures, fmt.Errorf("read %s %s: %w", object.resource.Resource, object.name, err))
			continue
		}
		if found.GetLabels()[proofLabel] != databaseValue {
			return fmt.Errorf("%s %s exists and does not belong to this proof", object.resource.Resource, object.name)
		}
		failures = append(failures, requestDeletion(ctx, client, found))
	}
	var left []string
	err := poll(ctx, "the proof's objects to go", settleTimeout, func(ctx context.Context) (bool, error) {
		// Not if one is unread: it may belong to somebody else.
		if read {
			if err := releaseKeptVolumes(ctx, kube); err != nil {
				return false, err
			}
		}
		found, err := databasesLeft(ctx, kube)
		if err == nil {
			left = found
		}
		return err == nil && len(found) == 0, err
	})
	if err != nil {
		failures = append(failures, fmt.Errorf("still present: %s: %w", strings.Join(left, ", "), err))
	}
	return errors.Join(failures...)
}

// releaseKeptVolumes lets the storage driver delete the proof's volumes that Velero
// left with the policy Retain, which it sets while it copies.
func releaseKeptVolumes(ctx context.Context, kube dynamic.Interface) error {
	list, err := kube.Resource(volumes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	var failures []error
	for _, volume := range list.Items {
		policy, _, _ := unstructured.NestedString(volume.Object, "spec", "persistentVolumeReclaimPolicy")
		if !ofDatabaseProof(volume) || policy != "Retain" || phase(&volume) != "Released" {
			continue
		}
		patch := fmt.Appendf(nil, `{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"persistentVolumeReclaimPolicy":"Delete"}}`,
			volume.GetUID(), volume.GetResourceVersion())
		if _, err := kube.Resource(volumes).Patch(ctx, volume.GetName(), types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			failures = append(failures, fmt.Errorf("release volume %s: %w", volume.GetName(), err))
		}
	}
	return errors.Join(failures...)
}

// ofDatabaseProof says whether a volume is or was claimed by this proof. While it copies,
// Velero holds the volume under the download's own name.
func ofDatabaseProof(volume unstructured.Unstructured) bool {
	space, _, _ := unstructured.NestedString(volume.Object, "spec", "claimRef", "namespace")
	name, _, _ := unstructured.NestedString(volume.Object, "spec", "claimRef", "name")
	return space == databaseNamespace || (space == veleroNamespace && name == databaseNamespace)
}

func databasesLeft(ctx context.Context, kube dynamic.Interface) ([]string, error) {
	var left []string
	for _, object := range []struct {
		resource schema.GroupVersionResource
		space    string
	}{{dataDownloads, veleroNamespace}, {namespaces, ""}} {
		_, err := kube.Resource(object.resource).Namespace(object.space).Get(ctx, databaseNamespace, metav1.GetOptions{})
		if err == nil {
			left = append(left, object.resource.Resource+" "+databaseNamespace)
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read %s: %w", object.resource.Resource, err)
		}
	}
	list, err := kube.Resource(volumes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	for _, volume := range list.Items {
		if ofDatabaseProof(volume) {
			left = append(left, "volume "+volume.GetName())
		}
	}
	return left, nil
}

func databaseMetadata(name, space string) map[string]any {
	metadata := map[string]any{"name": name, "labels": map[string]any{
		proofLabel: databaseValue, "velero.io/exclude-from-backup": "true",
	}}
	if space != "" {
		metadata["namespace"] = space
	}
	return metadata
}

func databaseSpace() map[string]any {
	metadata := databaseMetadata(databaseNamespace, "")
	labels := metadata["labels"].(map[string]any)
	labels["pod-security.kubernetes.io/enforce"] = "restricted"
	labels["pod-security.kubernetes.io/enforce-version"] = "latest"
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": metadata}
}

// closedPolicy keeps the restored data in its namespace: nothing reaches the
// copy, and the copy reaches nothing.
func closedPolicy() map[string]any {
	return map[string]any{
		"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": databaseMetadata(databaseName, databaseNamespace),
		"spec": map[string]any{
			"endpointSelector": map[string]any{},
			"ingressDeny":      []any{map[string]any{"fromEntities": []any{"all"}}},
			"egressDeny":       []any{map[string]any{"toEntities": []any{"all"}}},
		},
	}
}

// targetClaim asks for a volume that only Velero can supply: the selector keeps
// Longhorn from making an empty one, and Velero gives its volume that label.
func (c databaseCopy) targetClaim() map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": databaseMetadata(claimName, databaseNamespace),
		"spec": map[string]any{
			"accessModes": []any{"ReadWriteOnce"}, "storageClassName": proofStorageClass,
			"selector":  map[string]any{"matchLabels": map[string]any{"velero.io/dynamic-pv-restore": databaseNamespace}},
			"resources": map[string]any{"requests": map[string]any{"storage": c.size}},
		},
	}
}

func (c databaseCopy) download() map[string]any {
	return map[string]any{
		"apiVersion": "velero.io/v2alpha1", "kind": "DataDownload", "metadata": databaseMetadata(databaseNamespace, veleroNamespace),
		"spec": map[string]any{
			"targetVolume":          map[string]any{"namespace": databaseNamespace, "pvc": claimName, "pv": ""},
			"backupStorageLocation": "default", "datamover": "velero", "snapshotID": c.snapshot,
			"sourceNamespace": c.namespace, "operationTimeout": "10m0s", "nodeOS": "linux",
		},
	}
}

func (c databaseCopy) checkPod() map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod", "metadata": databaseMetadata(databaseName, databaseNamespace),
		"spec": map[string]any{
			"automountServiceAccountToken": false, "restartPolicy": "Never",
			"securityContext": map[string]any{
				"runAsNonRoot": true, "runAsUser": postgresUser, "runAsGroup": postgresUser, "fsGroup": postgresUser,
				"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": map[string]any{"type": "RuntimeDefault"},
			},
			"containers": []any{map[string]any{
				"name": databaseName, "image": c.image, "command": []any{"bash", "-c", checkDatabase},
				"env": []any{map[string]any{"name": "DATABASE", "value": c.database}},
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
					"capabilities": map[string]any{"drop": []any{"ALL"}},
				},
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "50m", "memory": "128Mi"},
					"limits":   map[string]any{"memory": "512Mi"},
				},
				"volumeMounts": []any{
					map[string]any{"name": claimName, "mountPath": "/restored"},
					map[string]any{"name": "tmp", "mountPath": "/tmp"},
				},
			}},
			"volumes": []any{
				map[string]any{"name": claimName, "persistentVolumeClaim": map[string]any{"claimName": claimName}},
				map[string]any{"name": "tmp", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "64Mi"}},
			},
		},
	}
}
