package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

func randomRecoveryValue() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("random")
	}
	return hex.EncodeToString(raw[:]), nil
}

func approvedBackupControllerImage(image string) bool {
	return regexp.MustCompile(`^(docker\.io/)?velero/velero:v1\.18\.4(@sha256:[0-9a-f]{64})?$`).MatchString(image)
}
func (d *recoveryDriver) list(ctx context.Context, kind, ns, selector string) ([]object, error) {
	args := []string{"get", veleroReadResource(kind), "--namespace=" + ns, "-o=json"}
	if selector != "" {
		args = append(args, "--selector="+selector)
	}
	data, err := d.k.call(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var o object
	if json.Unmarshal(data, &o) != nil || text(child(o, "metadata"), "continue") != "" || child(o, "metadata")["remainingItemCount"] != nil {
		return nil, errors.New("list-response")
	}
	raw, ok := o["items"].([]any)
	if !ok {
		return nil, errors.New("list-items")
	}
	entries := items(o, "items")
	if len(raw) != len(entries) {
		return nil, errors.New("list-shape")
	}
	return entries, nil
}
func (d *recoveryDriver) preflight(ctx context.Context) (string, error) {
	var err error
	d.stage = "serving-source"
	d.source, err = d.readSource(ctx)
	if err != nil {
		return "", err
	}
	if !d.i.backupOnly {
		d.stage = "namespace-policy-source"
		d.namespacePolicies, err = loadNamespacePolicies()
		if err != nil {
			return "", err
		}
		// Disposal needs the complete inventory before a restore starts.
		d.stage = "inventory-credential"
		if err = d.useCompleteInventory(d.env); err != nil {
			return "", err
		}
	}
	d.stage = "backup-controller"
	velero, found, err := d.lookup(ctx, "Deployment", "velero", "velero")
	if err != nil || !found {
		return "", errors.New("backup-controller")
	}
	versionOK := false
	for _, container := range items(child(child(child(velero, "spec"), "template"), "spec"), "containers") {
		if text(container, "name") == "velero" && approvedBackupControllerImage(text(container, "image")) {
			versionOK = true
		}
	}
	if !versionOK {
		return "", errors.New("backup-controller-version")
	}
	d.stage = "backup-location"
	location, found, err := d.lookup(ctx, "BackupStorageLocation", "default", "velero")
	if err != nil || !found || text(child(location, "status"), "phase") != "Available" || (text(child(location, "spec"), "accessMode") != "" && text(child(location, "spec"), "accessMode") != "ReadWrite") {
		return "", errors.New("backup-location")
	}
	d.stage = "backup-repository"
	repo, found, err := d.lookup(ctx, "BackupRepository", "private-mail-default-kopia", "velero")
	if err != nil || !found || text(child(repo, "spec"), "volumeNamespace") != "private-mail" || text(child(repo, "spec"), "backupStorageLocation") != "default" || text(child(repo, "spec"), "repositoryType") != "kopia" || text(child(repo, "status"), "phase") != "Ready" {
		return "", errors.New("backup-repository")
	}
	if !d.i.rehearsal {
		d.stage = "backup-volume-policy"
		policy, present, policyErr := d.lookup(ctx, "ConfigMap", recoveryBackupVolumePolicy, "velero")
		if policyErr != nil || !present || text(child(policy, "data"), "policy.yaml") == "" {
			return "", errors.New("backup-volume-policy")
		}
	}
	if !d.i.readOnly {
		if err = d.noBackupOverlap(ctx, time.Now()); err != nil {
			return "", err
		}
	}
	d.stage = "invocation-collision"
	for _, ref := range []ownedReference{{kind: "Namespace", name: d.i.namespace}, {kind: "StorageClass", name: d.i.namespace}, {kind: "Backup", name: d.i.namespace + "-backup", namespace: "velero"}, {kind: "DataDownload", name: d.i.namespace + "-download", namespace: "velero"}} {
		if _, exists, err := d.lookup(ctx, ref.kind, ref.name, ref.namespace); err != nil || exists {
			return "", errors.New("invocation-collision")
		}
	}
	if d.i.rehearsal || d.i.backupOnly {
		return "", nil
	}
	d.stage = "mailbox-credential"
	return mailboxPassword(d.env)
}
func (d *recoveryDriver) ref(kind, name, ns string) (ownedReference, error) {
	ref, ok := d.refs[(ownedReference{kind: kind, name: name, namespace: ns}).key()]
	if !ok {
		return ref, errors.New("untracked-resource")
	}
	return ref, nil
}

// takeCensus reports a refused census as the store and the part that refused.
func (d *recoveryDriver) takeCensus(ctx context.Context, store string, c *mailboxClient) (storeCensus, error) {
	d.stage = store + "-census"
	census, err := c.census(ctx)
	var refusal censusRefusal
	if errors.As(err, &refusal) {
		d.stage += "-" + refusal.part
	}
	return census, err
}

func (d *recoveryDriver) openSource(ctx context.Context) (*mailboxClient, func(), error) {
	password, err := d.preflight(ctx)
	if err != nil {
		return nil, nil, err
	}
	return d.connectSource(ctx, password)
}

// connectSource signs in to the serving mailbox and takes a census, so a store
// that cannot be counted is refused before anything is written.
func (d *recoveryDriver) connectSource(ctx context.Context, password string) (*mailboxClient, func(), error) {
	d.stage = "source-forward"
	endpoint, stopSource, err := d.forward(ctx, "private-mail", "private-mail-0", d.source.podUID)
	if err != nil {
		return nil, nil, err
	}
	d.stage = "source-session"
	original, err := newMailboxClient(endpoint, password)
	if err == nil {
		err = original.session(ctx)
	}
	if err != nil {
		stopSource()
		d.stage = sourceSessionFailure(err)
		return nil, nil, err
	}
	if _, err = d.takeCensus(ctx, "source", original); err != nil {
		stopSource()
		return nil, nil, err
	}
	return original, stopSource, nil
}

// markSource creates the diagnostic message and counts the store that holds it.
// No backup has been requested yet, so a refusal removes the message again, even
// in a cancelled run. The run counts as started unless that removal was verified.
func (d *recoveryDriver) markSource(ctx context.Context, original *mailboxClient) (*mailboxMarker, storeCensus, error) {
	d.stage = "source-marker"
	nonce, err := randomRecoveryValue()
	if err != nil {
		return nil, storeCensus{}, err
	}
	d.started = true
	marker, err := original.createMarker(ctx, nonce)
	var census storeCensus
	if err == nil {
		census, err = d.takeCensus(ctx, "source", original)
	}
	if err != nil {
		cleanupCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer finish()
		d.started = original.cleanupMarker(cleanupCtx, marker) != nil
		return nil, storeCensus{}, err
	}
	return marker, census, nil
}

func (d *recoveryDriver) execute(ctx context.Context) error {
	original, stopSource, err := d.openSource(ctx)
	if err != nil {
		return err
	}
	defer stopSource()
	after := time.Now().UTC().Truncate(time.Second)
	marker, sourceBefore, err := d.markSource(ctx, original)
	if err != nil {
		return err
	}
	snapshot, err := d.takeBackup(ctx, after)
	if err != nil {
		return err
	}
	sourceAfter, err := d.takeCensus(ctx, "source", original)
	if err != nil {
		return err
	}
	reader, _, err := d.restore(ctx, snapshot)
	if err != nil {
		return err
	}
	return d.proveRestored(ctx, reader, original, marker, sourceBefore, sourceAfter)
}

func (d *recoveryDriver) backupServingMailbox(ctx context.Context) error {
	if _, err := d.preflight(ctx); err != nil {
		return err
	}
	d.stage = "serving-source"
	if err := d.sourceRetained(ctx); err != nil {
		return err
	}
	_, err := d.takeBackup(ctx, time.Now().UTC().Truncate(time.Second))
	return err
}

func (d *recoveryDriver) takeBackup(ctx context.Context, after time.Time) (string, error) {
	d.stage = "backup"
	backup, err := d.create(ctx, backupManifest(d.i))
	if err != nil {
		return "", err
	}
	var completed object
	err = waitRecovery(ctx, 8*time.Minute, func() (bool, error) {
		live, err := d.owned(ctx, backup)
		if err != nil {
			return false, err
		}
		phase := text(child(live, "status"), "phase")
		switch phase {
		case "Completed":
			completed = live
			return true, nil
		case "Failed", "FailedValidation", "PartiallyFailed", "Deleting":
			return false, errors.New("backup-incomplete")
		}
		return false, nil
	})
	if err != nil {
		return "", err
	}
	volumes, err := d.list(ctx, "PodVolumeBackup", "velero", "velero.io/backup-uid="+backup.uid)
	if err != nil {
		return "", errors.New("backup-volume-count")
	}
	volume, err := sourceVolumeBackup(volumes, d.source.volume)
	if err != nil {
		return "", err
	}
	snapshot, err := proveBackup(completed, volume, d.source, d.i, backup.uid, after)
	if err != nil {
		return "", err
	}
	if err = d.sourceRetained(ctx); err != nil {
		return "", err
	}
	return snapshot, nil
}

// restore reads one backup of the source's volume into new, isolated storage and
// starts the reader on it. It returns the reader and its recovery administrator's secret.
func (d *recoveryDriver) restore(ctx context.Context, snapshot string) (reader ownedReference, admin string, err error) {
	d.stage = "isolated-storage"
	key, err := randomRecoveryValue()
	if err != nil {
		return reader, admin, err
	}
	admin, err = randomRecoveryValue()
	if err != nil {
		return reader, admin, err
	}
	for _, resource := range recoveryResources(d.i, key, "restore:"+admin) {
		sizeCopy(resource, d.source.claimSize)
		if _, err = d.create(ctx, resource); err != nil {
			return reader, admin, err
		}
	}
	reader, err = d.create(ctx, recoveryReader(d.i, d.image))
	if err != nil {
		return reader, admin, err
	}
	d.stage = "restore"
	transfer, err := d.create(ctx, downloadManifest(d.i, snapshot))
	if err != nil {
		return reader, admin, err
	}
	err = waitRecovery(ctx, 12*time.Minute, func() (bool, error) {
		live, err := d.owned(ctx, transfer)
		if err != nil {
			return false, err
		}
		spec, status := child(live, "spec"), child(live, "status")
		target := child(spec, "targetVolume")
		if text(spec, "snapshotID") != snapshot || text(spec, "sourceNamespace") != "private-mail" || text(spec, "backupStorageLocation") != "default" || text(target, "namespace") != d.i.namespace || text(target, "pvc") != "data" {
			return false, errors.New("transfer-identity")
		}
		switch text(status, "phase") {
		case "Completed":
			progress := child(status, "progress")
			total, ok := progress["totalBytes"].(float64)
			if !ok || total <= 0 || progress["bytesDone"] != total {
				return false, errors.New("transfer-progress")
			}
			return true, nil
		case "Failed", "Canceled", "Canceling":
			return false, errors.New("transfer-incomplete")
		}
		return false, nil
	})
	if err != nil {
		return reader, admin, err
	}
	d.stage = "storage-proof"
	if err = d.observeRestoredStorage(ctx); err != nil {
		return reader, admin, err
	}
	return reader, admin, d.waitRunning(ctx, reader, 2*time.Minute)
}

func (d *recoveryDriver) waitRunning(ctx context.Context, pod ownedReference, limit time.Duration) error {
	return waitRecovery(ctx, limit, func() (bool, error) {
		live, err := d.owned(ctx, pod)
		if err != nil {
			return false, err
		}
		phase := text(child(live, "status"), "phase")
		if phase == "Failed" || phase == "Succeeded" {
			return false, errors.New("reader-stopped")
		}
		return phase == "Running", nil
	})
}

// openReader forwards to one owned server and waits until it is ready.
func (d *recoveryDriver) openReader(ctx context.Context, pod, uid string) (string, func(), error) {
	d.stage = pod + "-forward"
	openReader := func(ctx context.Context) (string, func(), error) {
		return d.forward(ctx, d.i.namespace, pod, uid)
	}
	endpoint, stopReader, err := openReader(ctx)
	if err != nil {
		return "", nil, err
	}
	d.stage = pod + "-readiness"
	return waitReaderReady(ctx, endpoint, stopReader, openReader)
}

func (d *recoveryDriver) proveRestored(ctx context.Context, reader ownedReference, original *mailboxClient, marker *mailboxMarker, sourceBefore, sourceAfter storeCensus) error {
	endpoint, stopReader, err := d.openReader(ctx, "reader", reader.uid)
	if err != nil {
		return err
	}
	defer stopReader()
	recovered, err := newMailboxClient(endpoint, original.password)
	if err != nil {
		return err
	}
	recovered.account, recovered.disposable = original.account, true
	d.stage = "reader-session"
	if err = recovered.session(ctx); err != nil {
		return err
	}
	d.stage = "reader-message"
	if _, err = recovered.verifyMessage(ctx, marker.identity); err != nil {
		return err
	}
	restored, err := d.takeCensus(ctx, "reader", recovered)
	if err != nil {
		return err
	}
	d.stage = "reader-census-comparison"
	if d.verdicts, err = censusVerdicts(sourceBefore, sourceAfter, restored); err != nil {
		return err
	}
	d.stage = "restore-replica-proof"
	if err = d.verifyRestoredReplicaHealth(ctx); err != nil {
		return err
	}
	d.stage = "source-retention"
	if err = d.sourceRetained(ctx); err != nil {
		return err
	}
	if _, err = original.verifyMessage(ctx, marker.identity); err != nil {
		return err
	}
	d.stage = "marker-cleanup"
	if err = original.cleanupMarker(ctx, marker); err != nil {
		return err
	}
	return d.sourceRetained(ctx)
}

func (d *recoveryDriver) verifyRestoredReplicaHealth(ctx context.Context) error {
	return waitRecovery(ctx, 90*time.Second, func() (bool, error) {
		volume, found, err := d.lookup(ctx, "volumes.longhorn.io", d.volumeName, "longhorn-system")
		meta := child(volume, "metadata")
		if err != nil || !found || text(meta, "uid") != d.volumeUID || text(meta, "name") != d.volumeName || meta["deletionTimestamp"] != nil {
			return false, errors.New("restore-volume-identity")
		}
		status := child(volume, "status")
		if text(status, "state") != "attached" || text(status, "robustness") != "healthy" {
			return false, nil
		}
		replicas, err := d.list(ctx, "replicas.longhorn.io", "longhorn-system", "")
		if err != nil {
			return false, err
		}
		return longhorninventory.V2ReplicaQuorum(volume, replicas), nil
	})
}
func (d *recoveryDriver) observeRestoredStorage(ctx context.Context) error {
	return d.observeStorage(ctx, "data", &d.volumeName, &d.volumeUID, &d.pvUID)
}

// observeStorage proves one claim's storage, and that it never changes.
func (d *recoveryDriver) observeStorage(ctx context.Context, name string, volumeName, volumeUID, pvUID *string) error {
	claim, err := d.ref("PersistentVolumeClaim", name, d.i.namespace)
	if err != nil {
		return err
	}
	pvc, err := d.owned(ctx, claim)
	if err != nil {
		return err
	}
	bound := text(child(pvc, "spec"), "volumeName")
	if !kubernetesName.MatchString(bound) || bound == d.source.pv || claim.uid == d.source.claimUID {
		return errors.New("restored-volume-name")
	}
	pv, found, err := d.lookup(ctx, "PersistentVolume", bound, "")
	if err != nil || !found {
		return errors.New("restored-pv")
	}
	volume, found, err := d.lookup(ctx, "volumes.longhorn.io", bound, "longhorn-system")
	if err != nil || !found {
		return errors.New("restored-volume")
	}
	if err = proveClaimStorage(pvc, pv, volume, d.i, name, claim.uid, d.source.pv); err != nil {
		return err
	}
	boundPV, boundVolume := text(child(pv, "metadata"), "uid"), text(child(volume, "metadata"), "uid")
	if *volumeName != "" && (*volumeName != bound || *pvUID != boundPV || *volumeUID != boundVolume) {
		d.uncertain = true
		return errors.New("restored-backend-replaced")
	}
	*volumeName, *pvUID, *volumeUID = bound, boundPV, boundVolume
	return nil
}
