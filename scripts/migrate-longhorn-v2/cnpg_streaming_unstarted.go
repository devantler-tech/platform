package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

const retireUnstartedCNPGStreamOperation = "retire-unstarted-v2-database-stream"

var cnpgUnstartedPattern = regexp.MustCompile(`^retire-unstarted-v2-database-stream:(substrate-db|kagent-db):([1-9][0-9]{0,18}):([a-f0-9]{40}):([a-f0-9]{64})$`)
var errCNPGUnstartedRecovery = errors.New("the exact database streaming checkpoint is not proven to have stopped before its proof was complete")

type cnpgUnstartedConfirmation struct {
	database, run, source, journalDigest string
}

func authorizeCNPGUnstartedRecovery(getenv func(string) string) (cnpgUnstartedConfirmation, error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := cnpgUnstartedPattern.FindStringSubmatch(confirmation)
	if getenv("LONGHORN_V2_OPERATION") != retireUnstartedCNPGStreamOperation || getenv("LONGHORN_V2_NODE") != "" ||
		len(fields) != 5 || getenv("LONGHORN_V2_DATABASE") != fields[1] || !validCanonicalRunID(fields[2]) ||
		fields[2] == getenv("GITHUB_RUN_ID") {
		return cnpgUnstartedConfirmation{}, errCNPGUnstartedRecovery
	}
	return cnpgUnstartedConfirmation{database: fields[1], run: fields[2], source: fields[3], journalDigest: fields[4]}, authorizeWorkflow(getenv, confirmation)
}

type cnpgUnstartedAsset struct {
	key, api, kind, resource, namespace, name string
}

func cnpgUnstartedAssets(record cnpgStreamingRecoveryRecord) []cnpgUnstartedAsset {
	namespace := record.Cluster.Namespace
	prefix := "lh-cnpg-stream-" + record.Run
	fence := "lh-cnpg-stream-pod-" + record.Run
	assets := []cnpgUnstartedAsset{
		{"backup", "v1", "PersistentVolumeClaim", "persistentvolumeclaims", namespace, prefix + "-backup"},
		{"source-policy", "cilium.io/v2", "CiliumNetworkPolicy", "ciliumnetworkpolicies", namespace, prefix + "-stream-source"},
		{"copy-policy", "cilium.io/v2", "CiliumNetworkPolicy", "ciliumnetworkpolicies", namespace, prefix + "-copy"},
		{"copy-isolation", "networking.k8s.io/v1", "NetworkPolicy", "networkpolicies", namespace, prefix + "-copy-isolation"},
		{"gate", "v1", "ConfigMap", "configmaps", namespace, prefix + "-gate"},
		{"admission-binding", "admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding", "validatingadmissionpolicybindings", "", fence},
		{"admission-policy", "admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy", "validatingadmissionpolicies", "", fence},
	}
	replayPolicy := text(cnpgStreamingReplayIsolation(namespace).denyPolicy(record.Run, record.Source, cnpgStreamingRecoveryOwner), "metadata", "name")
	// The Pods go first, then the claims: a volume cannot detach before its Pods.
	for _, asset := range []cnpgUnstartedAsset{
		{"replay", "v1", "PersistentVolumeClaim", "persistentvolumeclaims", namespace, prefix + "-replay"},
		{"replay-policy", "cilium.io/v2", "CiliumNetworkPolicy", "ciliumnetworkpolicies", namespace, replayPolicy},
		{"copy-pod", "v1", "Pod", "pods", namespace, prefix + "-copy"},
		{"replay-pod", "v1", "Pod", "pods", namespace, prefix + "-replay"},
	} {
		if cnpgStageRecorded(record, asset.key) {
			assets = append([]cnpgUnstartedAsset{asset}, assets...)
		}
	}
	return assets
}

func cnpgStageRecorded(record cnpgStreamingRecoveryRecord, key string) bool {
	return record.Resources[key] != (benchmarkResource{})
}

// cnpgStagePod names the Pod that mounts the claim of a stage for writing. Without that
// Pod the claim waits for its first consumer and has no volume.
func cnpgStagePod(claim string) string {
	return map[string]string{"backup": "copy-pod", "replay": "replay-pod"}[claim]
}

// cnpgStoppedGates lists the gate states that a run can leave behind in its phase. A
// phase it does not know, such as the one of a complete proof, has none and is refused.
func cnpgStoppedGates(record cnpgStreamingRecoveryRecord) []string {
	const closed, between, finished = "hold", "hold-replay", "finished"
	released := record.Run + ":" + record.Source
	replay := released + ":replay"
	return map[string][]string{
		"qualified":               {closed},
		"copy-released-requested": {closed, released}, "copy-released": {released},
		"copy-closed-requested": {released, between}, "copy-closed": {between}, "copy-verified": {between},
		"replay-released-requested": {between, replay}, "replay-released": {replay},
		"replay-closed-requested": {replay, finished}, "replay-closed": {finished}, "replay-verified": {finished},
	}[record.Phase]
}

// cnpgStoppedPod reports whether a Pod of this run has ended. One that only waited can
// only have failed.
func cnpgStoppedPod(record cnpgStreamingRecoveryRecord, pod object) bool {
	phase := text(pod, "status", "phase")
	return phase == "Failed" || phase == "Succeeded" && record.Phase != "qualified"
}

// cnpgNeverPlaced reports a Pod of this run that no server ever took: it cannot have run,
// and its claim still waits for a first consumer. Its deadline does not start before a
// server takes it, so it never ends by itself. Removing it needs its observed version,
// which a placement in the meantime would change.
func cnpgNeverPlaced(record cnpgStreamingRecoveryRecord, claim string, pod object) bool {
	return cnpgVolumeMayLack(record, claim) && text(pod, "status", "phase") == "Pending" && value(pod, "spec", "nodeName") == nil
}

// cnpgVolumeMayLack reports a stage that stopped before the journal recorded its volume.
func cnpgVolumeMayLack(record cnpgStreamingRecoveryRecord, claim string) bool {
	_, recorded, valid := cnpgUnstartedVolume(record, claim)
	return valid && recorded == nil
}

// cnpgUnstartedVolume names the volume behind the claim of a stage, with its two
// identities when the journal already has them. The volume is kept: the copy only reads
// the database, so the run's assets can go, but the volume can hold a part of the data.
func cnpgUnstartedVolume(record cnpgStreamingRecoveryRecord, claim string) (string, map[string]benchmarkResource, bool) {
	handle := "pvc-" + record.Resources[claim].UID
	pv, longhorn := record.Resources[claim+"-pv"], record.Resources[claim+"-longhorn"]
	if pv == (benchmarkResource{}) && longhorn == (benchmarkResource{}) {
		// The journal records a volume before the gate of its stage opens.
		return handle, nil, record.Phase == "qualified" || claim == "replay" && !strings.HasPrefix(record.Phase, "replay-")
	}
	return handle, map[string]benchmarkResource{claim + "-pv": pv, claim + "-longhorn": longhorn},
		cnpgStageRecorded(record, cnpgStagePod(claim)) && stageResourceMatches(pv, handle, "") &&
			stageResourceMatches(longhorn, handle, "longhorn-system") && pv.UID != longhorn.UID
}

func (a cnpgUnstartedAsset) reference() (kind, path string) {
	path = "/apis/" + a.api
	kind = a.resource + "." + strings.SplitN(a.api, "/", 2)[0]
	if a.api == "v1" {
		path, kind = "/api/v1", a.resource
	}
	if a.namespace != "" {
		path += "/namespaces/" + a.namespace
	}
	return kind, path + "/" + a.resource + "/" + a.name
}

func bindCNPGUnstartedRecovery(cm object, prior cnpgUnstartedConfirmation) (cnpgStreamingRecoveryRecord, error) {
	var record cnpgStreamingRecoveryRecord
	namespace := map[string]string{"substrate-db": "ate-system", "kagent-db": "kagent"}[prior.database]
	id := benchmarkIdentity(cm)
	encoded := text(cm, "data", "record")
	digest := sha256.Sum256([]byte(id.UID + "\n" + encoded))
	if namespace == "" || !validBenchmarkOwner(prior.run, prior.source) ||
		!recoveredNativeObject(cm, "v1", "ConfigMap", cnpgStreamingRecoveryJournalNamespace) ||
		id.Name != "lh-cnpg-stream-"+prior.database || hex.EncodeToString(digest[:]) != prior.journalDigest ||
		text(cm, "metadata", "annotations", cnpgStreamingRecoveryOwner) != prior.run+":"+prior.source ||
		len(valueObject(cm, "data")) != 1 || len(encoded) > 24<<10 || json.Unmarshal([]byte(encoded), &record) != nil ||
		record.Version != 1 || !record.validSourceBinding() || record.Run != prior.run || record.Source != prior.source || record.Database != prior.database ||
		cnpgStoppedGates(record) == nil || record.PendingResource != "" ||
		!inventoryTarget.MatchString(record.Node) || !stageResourceMatches(record.Cluster, prior.database, namespace) ||
		!stageResourceMatches(record.Standby, record.Standby.Name, namespace) ||
		!benchmarkDynamicVolume.MatchString(record.SourcePV.Name) || !stageResourceMatches(record.SourcePV, record.SourcePV.Name, "") ||
		!stageResourceMatches(record.SourceLH, record.SourcePV.Name, "longhorn-system") ||
		!record.Barrier.InRecovery || validPostgresState(record.Barrier) != nil {
		return cnpgStreamingRecoveryRecord{}, errCNPGUnstartedRecovery
	}
	canonical, err := json.Marshal(record)
	_, standbyErr := cnpgInstanceID(record.Standby.Name, record.Database)
	assets := cnpgUnstartedAssets(record)
	_, recorded, volumeOK := cnpgUnstartedVolume(record, "backup")
	_, replayed, replayOK := cnpgUnstartedVolume(record, "replay")
	recorded = maps.Clone(recorded)
	if recorded == nil {
		recorded = map[string]benchmarkResource{}
	}
	maps.Copy(recorded, replayed)
	if err != nil || standbyErr != nil || string(canonical) != encoded || !volumeOK || !replayOK ||
		len(record.Resources) != len(assets)+len(recorded) {
		return cnpgStreamingRecoveryRecord{}, errCNPGUnstartedRecovery
	}
	seen := map[string]bool{}
	originals := []benchmarkResource{id, record.Cluster, record.Standby, record.SourcePV, record.SourceLH}
	for _, resource := range recorded {
		originals = append(originals, resource)
	}
	for _, original := range originals {
		if seen[original.UID] {
			return cnpgStreamingRecoveryRecord{}, errCNPGUnstartedRecovery
		}
		seen[original.UID] = true
	}
	for _, asset := range assets {
		resource := record.Resources[asset.key]
		if !stageResourceMatches(resource, asset.name, asset.namespace) || seen[resource.UID] {
			return cnpgStreamingRecoveryRecord{}, errCNPGUnstartedRecovery
		}
		seen[resource.UID] = true
	}
	return record, nil
}

func verifyUnstartedCNPGRecoveryRun(ctx context.Context, c client, record cnpgStreamingRecoveryRecord) error {
	if !record.validSourceBinding() {
		return errCNPGUnstartedRecovery
	}
	first, err := readFinishedMigrationRun(ctx, c, record.Run, record.workflowSource())
	if err != nil || first.Attempt != 1 || first.Conclusion != "failure" || first.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errors.Join(err, errCNPGUnstartedRecovery)
	}
	return nil
}

func retireUnstartedCNPGStreamingRecovery(ctx context.Context, c client, source, run string, prior cnpgUnstartedConfirmation) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == prior.run {
		return errCNPGUnstartedRecovery
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	name := "lh-cnpg-stream-" + prior.database
	cm, err := c.get(ctx, "configmap", cnpgStreamingRecoveryJournalNamespace, name, false)
	if err != nil {
		return err
	}
	record, err := bindCNPGUnstartedRecovery(cm, prior)
	if err != nil {
		return err
	}
	journal := cnpgStreamingRecoveryJournal{c: c, identity: benchmarkIdentity(cm), record: record}
	binding, err := readCNPGStreamingRecoverySource(ctx, c, record.Database, source)
	if err != nil || !sameUnstartedSource(binding, record) {
		return errors.Join(err, errCNPGUnstartedRecovery)
	}
	for _, asset := range cnpgUnstartedAssets(record) {
		if _, err := journal.readUnstartedAsset(ctx, asset); err != nil {
			return err
		}
	}
	if err := journal.verifyUnstartedStorage(ctx); err != nil {
		return err
	}
	if err := verifyUnstartedCNPGRecoveryRun(ctx, c, record); err != nil {
		return err
	}
	for _, asset := range cnpgUnstartedAssets(record) {
		if _, err := journal.current(ctx); err != nil {
			return err
		}
		observed, err := journal.readUnstartedAsset(ctx, asset)
		if err != nil {
			return err
		}
		if observed == nil {
			continue
		}
		if cnpgStagePod(asset.key) != "" {
			if err := journal.waitForUnstartedVolumeDetached(ctx, asset.key); err != nil {
				return err
			}
			if err := journal.verifyUnstartedBackupFence(ctx); err != nil {
				return err
			}
		}
		kind, path := asset.reference()
		remove := func() error { return c.deleteObserved(ctx, source, path, observed) }
		if asset.kind == "Pod" {
			remove = func() error { return c.removeUnstartedCopy(ctx, source, path, observed) }
		}
		if err := remove(); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
			actual, err := c.get(ctx, kind, asset.namespace, asset.name, true)
			if err != nil {
				return err
			}
			if actual != nil {
				return errCNPGUnstartedRecovery
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, claim := range []string{"backup", "replay"} {
		if err := journal.waitForUnstartedVolumeDetached(ctx, claim); err != nil {
			return err
		}
	}
	if err := journal.verifyUnstartedStorage(ctx); err != nil {
		return err
	}
	cm, err = journal.current(ctx)
	if err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + cnpgStreamingRecoveryJournalNamespace + "/configmaps/" + name
	if err := c.deleteObserved(ctx, source, path, cm); err != nil {
		return err
	}
	return waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "configmap", cnpgStreamingRecoveryJournalNamespace, name, true)
		if err != nil {
			return err
		}
		if current != nil {
			return errCNPGUnstartedRecovery
		}
		return nil
	})
}

// cnpgCopyHeldByItsFence reports a copy Pod whose foreground deletion was accepted, but
// whose last finalizer the Pod fence did not let the garbage collector remove.
func cnpgCopyHeldByItsFence(pod object) bool {
	return value(pod, "metadata", "deletionTimestamp") != nil &&
		reflect.DeepEqual(value(pod, "metadata", "finalizers"), []any{"foregroundDeletion"})
}

// removeUnstartedCopy removes the ended copy Pod. The fence lets the executor finish what
// it denied the garbage collector; nothing is owned by this Pod.
func (c client) removeUnstartedCopy(ctx context.Context, source, path string, pod object) error {
	if !cnpgCopyHeldByItsFence(pod) {
		return c.deleteObservedWithPropagation(ctx, source, path, pod, cnpgStreamingPodPropagation)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	return c.patch(ctx, "pods", text(pod, "metadata", "namespace"), pod,
		object{"op": "test", "path": "/metadata/finalizers", "value": []any{"foregroundDeletion"}},
		object{"op": "remove", "path": "/metadata/finalizers"})
}

// sameUnstartedSource reports whether the live standby still serves from the
// recorded storage. Its Pod may have been replaced since: every restart does that,
// and no copy of the original Pod is used again.
func sameUnstartedSource(binding cnpgStreamSource, record cnpgStreamingRecoveryRecord) bool {
	return binding.Cluster == record.Cluster && binding.PV == record.SourcePV && binding.Volume == record.SourceLH &&
		binding.Member.Name == record.Standby.Name && binding.Member.Namespace == record.Standby.Namespace &&
		binding.State.SystemID == record.Barrier.SystemID
}

// Keep the exact Pod fence installed until the unbound claim has gone. This
// prevents a new consumer from appearing between inventory and claim retirement.
//
// The fence names the address and the image of the Pod it was made for, so it cannot
// be rendered again once that Pod was replaced. Kubernetes raises the generation with
// every change of a spec: the recorded UID at generation 1 is the original fence.
func (j cnpgStreamingRecoveryJournal) verifyUnstartedBackupFence(ctx context.Context) error {
	r := j.record
	name := r.Resources["admission-policy"].Name
	policy, err := j.c.get(ctx, "validatingadmissionpolicies.admissionregistration.k8s.io", "", name, false)
	if err != nil {
		return err
	}
	binding, err := j.c.get(ctx, "validatingadmissionpolicybindings.admissionregistration.k8s.io", "", name, false)
	if err != nil {
		return err
	}
	for _, installed := range []object{policy, binding} {
		if generation, ok := nativeObservationUint(value(installed, "metadata", "generation")); !ok || generation != 1 {
			return errCNPGUnstartedRecovery
		}
	}
	receipt := benchmarkFenceReceipt{PolicyUID: r.Resources["admission-policy"].UID, BindingUID: r.Resources["admission-binding"].UID}
	if !matchesOwnedBenchmarkFence(policy, binding, policy, receipt) {
		return errCNPGUnstartedRecovery
	}
	return j.verifyUnstartedStorage(ctx)
}

func (j cnpgStreamingRecoveryJournal) readUnstartedAsset(ctx context.Context, asset cnpgUnstartedAsset) (object, error) {
	kind, _ := asset.reference()
	actual, err := j.c.get(ctx, kind, asset.namespace, asset.name, true)
	if err != nil || actual == nil {
		return nil, err
	}
	present := actual
	if asset.kind == "Pod" && cnpgCopyHeldByItsFence(actual) {
		present = maps.Clone(actual)
		present["metadata"] = maps.Clone(valueObject(actual, "metadata"))
		delete(valueObject(present, "metadata"), "deletionTimestamp")
	}
	if !recoveredNativeObject(present, asset.api, asset.kind, asset.namespace) ||
		benchmarkIdentity(actual) != j.record.Resources[asset.key] ||
		text(actual, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source {
		return nil, errCNPGUnstartedRecovery
	}
	var owners any
	if asset.key == "admission-binding" {
		policy := j.record.Resources["admission-policy"]
		owners = value(benchmarkDenyBinding(policy.Name, policy.UID), "metadata", "ownerReferences")
	}
	if !reflect.DeepEqual(value(actual, "metadata", "ownerReferences"), owners) {
		return nil, errCNPGUnstartedRecovery
	}
	switch asset.key {
	case "copy-pod", "replay-pod":
		claim := map[string]string{"copy-pod": "backup", "replay-pod": "replay"}[asset.key]
		if !cnpgStoppedPod(j.record, actual) && !cnpgNeverPlaced(j.record, claim, actual) {
			return nil, errCNPGUnstartedRecovery
		}
	case "backup", "replay":
		phase, volume, node := "Pending", "", value(actual, "metadata", "annotations", "volume.kubernetes.io/selected-node")
		// Without a server for its Pod the claim has no volume, as before that Pod.
		unused := cnpgVolumeMayLack(j.record, asset.key) && text(actual, "status", "phase") == phase
		if cnpgStageRecorded(j.record, cnpgStagePod(asset.key)) && !unused {
			phase, node = "Bound", nil
			volume, _, _ = cnpgUnstartedVolume(j.record, asset.key)
		}
		if text(actual, "status", "phase") != phase || text(actual, "spec", "volumeName") != volume ||
			text(actual, "spec", "storageClassName") != "longhorn-v2" || !providerRWOFilesystem(actual) ||
			text(actual, "spec", "resources", "requests", "storage") != "5Gi" ||
			node != nil ||
			value(actual, "spec", "dataSource") != nil || value(actual, "spec", "dataSourceRef") != nil {
			return nil, errCNPGUnstartedRecovery
		}
	case "gate":
		if len(valueObject(actual, "data")) != 1 || !slices.Contains(cnpgStoppedGates(j.record), text(actual, "data", "state")) {
			return nil, errCNPGUnstartedRecovery
		}
	}
	return actual, nil
}

func (j cnpgStreamingRecoveryJournal) verifyUnstartedStorage(ctx context.Context) error {
	r := j.record
	claim := r.Resources["backup"]
	prefix := "lh-cnpg-stream-" + r.Run
	pods, err := j.c.list(ctx, "pods", claim.Namespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		name := text(pod, "metadata", "name")
		id := benchmarkIdentity(pod)
		stage := ""
		for _, claim := range []string{"backup", "replay"} {
			if id != (benchmarkResource{}) && id == r.Resources[cnpgStagePod(claim)] {
				stage = claim
			}
		}
		if stage != "" && (cnpgStoppedPod(r, pod) || cnpgNeverPlaced(r, stage, pod)) {
			continue
		}
		if strings.HasPrefix(name, prefix+"-") || text(pod, "metadata", "labels", cnpgStreamingRunLabel) == r.Run ||
			podReferencesClaim(pod, claim.Name) || podReferencesClaim(pod, prefix+"-replay") {
			return errCNPGUnstartedRecovery
		}
	}
	if !cnpgStageRecorded(r, "replay") {
		if replay, err := j.c.get(ctx, "persistentvolumeclaim", claim.Namespace, prefix+"-replay", true); err != nil || replay != nil {
			return errors.Join(err, errCNPGUnstartedRecovery)
		}
	} else if err := j.verifyUnstartedClaimStorage(ctx, "replay"); err != nil {
		return err
	}
	return j.verifyUnstartedClaimStorage(ctx, "backup")
}

// verifyUnstartedClaimStorage proves that a claim has its one kept volume, or none when
// no Pod ever used it.
func (j cnpgStreamingRecoveryJournal) verifyUnstartedClaimStorage(ctx context.Context, key string) error {
	claim := j.record.Resources[key]
	if cnpgStageRecorded(j.record, cnpgStagePod(key)) {
		if volume, err := j.readUnstartedVolume(ctx, key); err != nil || volume != nil {
			return err
		}
	}
	handle := "pvc-" + claim.UID
	volumes, err := j.c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return err
	}
	for _, pv := range volumes {
		if text(pv, "metadata", "name") == handle || text(pv, "spec", "csi", "volumeHandle") == handle ||
			text(pv, "spec", "claimRef", "uid") == claim.UID ||
			(text(pv, "spec", "claimRef", "namespace") == claim.Namespace && text(pv, "spec", "claimRef", "name") == claim.Name) {
			return errCNPGUnstartedRecovery
		}
	}
	for _, kind := range []string{"volumes.longhorn.io", "volumeattachments.longhorn.io"} {
		backing, err := j.c.get(ctx, kind, "longhorn-system", handle, true)
		if err != nil || backing != nil {
			return errors.Join(err, errCNPGUnstartedRecovery)
		}
	}
	return j.c.verifyV2StageHasNoCSIAttachment(ctx, handle, handle, errCNPGUnstartedRecovery)
}

// readUnstartedVolume proves that the volume of a stage is the one made for its claim, and
// that removing the claim keeps it. It returns none when no volume was ever made, as for a
// Pod that no server took.
func (j cnpgStreamingRecoveryJournal) readUnstartedVolume(ctx context.Context, key string) (object, error) {
	claim := j.record.Resources[key]
	handle, recorded, _ := cnpgUnstartedVolume(j.record, key)
	mayLack := cnpgVolumeMayLack(j.record, key)
	pv, pvErr := j.c.get(ctx, "persistentvolume", "", handle, mayLack)
	volume, volumeErr := j.c.get(ctx, "volumes.longhorn.io", "longhorn-system", handle, mayLack)
	if err := errors.Join(pvErr, volumeErr); err != nil {
		return nil, err
	}
	if mayLack && pv == nil && volume == nil {
		live, err := j.c.get(ctx, "persistentvolumeclaims", claim.Namespace, claim.Name, true)
		if err != nil || live != nil && (text(live, "status", "phase") != "Pending" || text(live, "spec", "volumeName") != "") {
			return nil, errors.Join(err, errCNPGUnstartedRecovery)
		}
		return nil, nil
	}
	if !recoveredNativeObject(pv, "v1", "PersistentVolume", "") || text(pv, "metadata", "name") != handle ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "csi", "volumeHandle") != handle ||
		text(pv, "spec", "claimRef", "uid") != claim.UID || text(pv, "spec", "claimRef", "name") != claim.Name ||
		text(pv, "spec", "claimRef", "namespace") != claim.Namespace ||
		!recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") || text(volume, "metadata", "name") != handle ||
		text(volume, "spec", "dataEngine") != "v2" || text(volume, "spec", "size") != "5368709120" ||
		recorded != nil && (benchmarkIdentity(pv) != recorded[key+"-pv"] || benchmarkIdentity(volume) != recorded[key+"-longhorn"]) {
		return nil, errCNPGUnstartedRecovery
	}
	return volume, nil
}

func (j cnpgStreamingRecoveryJournal) waitForUnstartedVolumeDetached(ctx context.Context, claim string) error {
	if !cnpgStageRecorded(j.record, cnpgStagePod(claim)) {
		return nil
	}
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		volume, err := j.readUnstartedVolume(ctx, claim)
		if err != nil || volume == nil {
			return err
		}
		if err := verifyBenchmarkDetachedBackendState(volume); err != nil {
			return err
		}
		handle := text(volume, "metadata", "name")
		return j.c.verifyV2StageHasNoCSIAttachment(ctx, handle, handle, errCNPGUnstartedRecovery)
	})
}
