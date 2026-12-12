package main

import (
	"context"
	"encoding/json"
	"time"
)

const rustFSCopyJournalName = "longhorn-v2-rustfs-copy"

type rustFSCopyRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	StageID                                benchmarkResource
	Service                                benchmarkResource
	Stage                                  rustFSStageRecord
	Original                               rustFSSource
	ExplicitHelmSuspend                    bool
	EarlyRestore                           bool `json:",omitempty"`
	EarlyCleanupComplete                   bool `json:",omitempty"`
	Marker, Copy                           benchmarkResource
	CopyRetryRun                           string `json:",omitempty"`
	ReusedStage                            bool   `json:",omitempty"`
	MarkerTime, StopRequested, Exited      int64
	ShutdownFence, ConsumerFence, PVFence  benchmarkFenceReceipt
	HelmFence                              benchmarkFenceReceipt `json:",omitzero"`
	ActivationFence                        benchmarkFenceReceipt
	RetainedClaimFence                     benchmarkFenceReceipt
	ActivationReplicaSet, ServingPod       benchmarkResource
	ActivationReplacement                  benchmarkResource `json:",omitzero"`
	ServingContainer, V2ObjectWitness      string
	Backup                                 rustFSBackupReceipt
	Restore                                rustFSOriginalRestore
	Digest, ObjectWitness, ReleaseSpec     string
	Phase                                  string
}

func (r rustFSCopyRecord) valid() bool {
	if !validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource || !r.Stage.valid() || !r.Stage.Detached ||
		!retentionDigest.MatchString(r.ObjectWitness) || !retentionDigest.MatchString(r.ReleaseSpec) ||
		!r.Backup.valid() || !r.Restore.valid(r.Phase, r.Exited) ||
		r.Run == r.Stage.AttemptRun || !stageResourceMatches(r.StageID, rustFSStageRecordName, "longhorn-system") ||
		!stageResourceMatches(r.Service, rustFSWorkload, rustFSNamespace) ||
		r.Original.Claim != r.Stage.Original || r.Original.PV != r.Stage.OriginalPV ||
		r.Original.Volume != r.Stage.OriginalVolume || !inventoryTarget.MatchString(r.Original.Node) ||
		!postgresContainerID.MatchString(r.Original.Container) || r.Original.Generation == 0 ||
		!stageResourceMatches(r.Original.Release, rustFSRelease, rustFSNamespace) ||
		!stageResourceMatches(r.Original.Deployment, rustFSWorkload, rustFSNamespace) ||
		!isolationUID.MatchString(r.Original.Pod.UID) || r.Original.Pod.Namespace != rustFSNamespace {
		return false
	}
	start, err := time.Parse(time.RFC3339Nano, r.Original.StartedAt)
	if err != nil {
		return false
	}
	var zero benchmarkResource
	if r.Marker == zero && r.MarkerTime != 0 ||
		r.Marker != zero && !stageResourceMatches(r.Marker, "rustfs-v2-marker-"+r.Run, rustFSNamespace) ||
		r.MarkerTime != 0 && r.MarkerTime < start.Unix() {
		return false
	}
	for _, proof := range [...]benchmarkFenceReceipt{r.ShutdownFence, r.ConsumerFence, r.PVFence, r.HelmFence, r.ActivationFence, r.RetainedClaimFence} {
		if proof.PolicyUID != "" && !isolationUID.MatchString(proof.PolicyUID) ||
			proof.BindingUID != "" && (!isolationUID.MatchString(proof.BindingUID) ||
				proof.PolicyUID == "" || proof.PolicyUID == proof.BindingUID) {
			return false
		}
	}
	if r.RetainedClaimFence != (benchmarkFenceReceipt{}) && r.Phase != "v2-verified" && r.Phase != "serving-v2" {
		return false
	}
	if r.StopRequested != 0 && (r.MarkerTime <= 0 || r.StopRequested < r.MarkerTime ||
		r.ShutdownFence.BindingUID == "" || r.ConsumerFence.BindingUID == "" || r.PVFence.BindingUID == "" || r.HelmFence.BindingUID == "") ||
		r.Exited != 0 && (r.StopRequested == 0 || r.Exited < r.StopRequested) {
		return false
	}
	if r.Copy != zero && (!stageResourceMatches(r.Copy, "rustfs-v2-copy-"+r.Run, rustFSNamespace) || r.Exited == 0) ||
		r.Digest != "" && (r.Copy == zero || !retentionDigest.MatchString(r.Digest)) {
		return false
	}
	if r.CopyRetryRun != "" && (r.Exited == 0 || !validCanonicalRunID(r.CopyRetryRun) || r.CopyRetryRun == r.Run) {
		return false
	}
	if (r.EarlyRestore && (!rustFSBeforeStop(r.Phase) && r.Phase != "original-serving" || r.Restore.Requested)) ||
		(r.EarlyCleanupComplete && !r.EarlyRestore) {
		return false
	}
	if r.ActivationReplicaSet != zero && (!stageResourceMatches(r.ActivationReplicaSet, r.ActivationReplicaSet.Name, rustFSNamespace) ||
		r.ActivationReplicaSet == r.Original.ReplicaSet ||
		(r.Phase != "activation-requested" && r.Phase != "v2-start-requested" && r.Phase != "v2-verified" && r.Phase != "serving-v2")) ||
		r.ActivationReplicaSet == zero && r.ActivationFence != (benchmarkFenceReceipt{}) ||
		r.ServingPod != zero && (!stageResourceMatches(r.ServingPod, r.ServingPod.Name, rustFSNamespace) ||
			r.ServingPod == r.Original.Pod || r.ActivationFence.BindingUID == "" ||
			(r.Phase != "v2-verified" && r.Phase != "serving-v2")) {
		return false
	}
	if r.ServingPod == zero {
		if r.ServingContainer != "" || r.V2ObjectWitness != "" {
			return false
		}
	} else if !postgresContainerID.MatchString(r.ServingContainer) || r.ServingContainer == r.Original.Container ||
		!retentionDigest.MatchString(r.V2ObjectWitness) {
		return false
	}
	if r.ActivationReplacement != zero && ((r.Phase != "activation-requested" && r.Phase != "v2-start-requested") ||
		r.Restore.Requested || r.ActivationFence.BindingUID == "" ||
		!stageResourceMatches(r.ActivationReplacement, r.ActivationReplacement.Name, rustFSNamespace) ||
		r.ActivationReplacement.UID == r.ActivationReplicaSet.UID || r.ActivationReplacement.UID == r.Original.ReplicaSet.UID) {
		return false
	}
	switch r.Phase {
	case "qualified":
		return r.Marker == zero && r.stopFenceReceipts() == [4]benchmarkFenceReceipt{}
	case "marker-requested":
		return r.MarkerTime == 0 && r.stopFenceReceipts() == [4]benchmarkFenceReceipt{}
	case "marker-observed":
		return r.MarkerTime > 0 && r.StopRequested == 0
	case "source-stop-requested":
		return r.StopRequested > 0 && r.Exited == 0
	case "source-stopped":
		return r.Exited > 0 && r.Copy == zero
	case "copy-requested":
		return r.Exited > 0 && r.Digest == ""
	case "copy-verified", "activation-requested":
		return r.Digest != ""
	case "v2-start-requested":
		return r.Digest != "" && r.ActivationFence.BindingUID != ""
	case "v2-verified":
		return r.Digest != "" && r.ServingPod != zero
	case "serving-v2":
		return r.Digest != "" && r.ServingPod != zero && r.RetainedClaimFence.BindingUID != ""
	case "original-serving":
		return r.EarlyRestore && (r.StopRequested == 0 || r.EarlyCleanupComplete) && r.Exited == 0 && r.Copy == zero && r.Digest == ""
	}
	return false
}

func readRustFSCopyRecord(cm object) (rustFSCopyRecord, error) {
	raw := text(cm, "data", "record")
	var r rustFSCopyRecord
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != rustFSCopyJournalName || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 24<<10 || json.Unmarshal([]byte(raw), &r) != nil || !r.valid() ||
		text(cm, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
		return rustFSCopyRecord{}, errRustFSCopy
	}
	canonical, err := json.Marshal(r)
	if err != nil || string(canonical) != raw {
		return rustFSCopyRecord{}, errRustFSCopy
	}
	return r, nil
}

func (r rustFSCopyRecord) accepts(next rustFSCopyRecord) bool {
	if !r.valid() || !next.valid() || next == r || r.Phase == "serving-v2" || r.Phase == "original-serving" ||
		r.Restore.Pod != (benchmarkResource{}) {
		return false
	}
	expected := r
	if next.AttemptRun != r.AttemptRun {
		expected.AttemptRun, expected.AttemptSource = next.AttemptRun, next.AttemptSource
		return expected == next
	}
	if r.Phase == "source-stop-requested" && !r.EarlyRestore && next.Restore.Requested {
		expected.Phase, expected.Exited = "source-stopped", next.Exited
		expected.Restore.Requested = true
		return expected == next
	}
	if r.Restore != next.Restore {
		expected.Restore = next.Restore
		return expected == next && r.Restore.accepts(next.Restore)
	}
	if r.Restore.Requested {
		return false
	}
	if r.ActivationReplacement != (benchmarkResource{}) {
		expected.ActivationReplicaSet = r.ActivationReplacement
		expected.ActivationReplacement = benchmarkResource{}
		return expected == next
	}
	if next.ActivationReplacement != (benchmarkResource{}) {
		expected.ActivationReplacement = next.ActivationReplacement
		return expected == next
	}
	if rustFSCanRestoreBeforeStop(r) {
		switch {
		case !r.EarlyRestore && next.EarlyRestore:
			expected.EarlyRestore = true
			return expected == next
		case r.EarlyRestore && !r.EarlyCleanupComplete:
			expected.EarlyCleanupComplete = true
			return expected == next
		case r.EarlyRestore:
			expected.Phase = "original-serving"
			return expected == next
		}
	}
	switch r.Phase {
	case "qualified":
		expected.Phase = "marker-requested"
	case "marker-requested":
		if r.Marker == (benchmarkResource{}) {
			expected.Marker = next.Marker
		} else {
			expected.Phase, expected.MarkerTime = "marker-observed", next.MarkerTime
		}
	case "marker-observed":
		switch {
		case r.ShutdownFence != next.ShutdownFence:
			if !extendRustFSCopyFence(r.ShutdownFence, next.ShutdownFence) {
				return false
			}
			expected.ShutdownFence = next.ShutdownFence
		case r.ConsumerFence != next.ConsumerFence:
			if !extendRustFSCopyFence(r.ConsumerFence, next.ConsumerFence) {
				return false
			}
			expected.ConsumerFence = next.ConsumerFence
		case r.PVFence != next.PVFence:
			if !extendRustFSCopyFence(r.PVFence, next.PVFence) {
				return false
			}
			expected.PVFence = next.PVFence
		case r.HelmFence != next.HelmFence:
			if !extendRustFSCopyFence(r.HelmFence, next.HelmFence) {
				return false
			}
			expected.HelmFence = next.HelmFence
		default:
			expected.Phase, expected.StopRequested = "source-stop-requested", next.StopRequested
			expected.ObjectWitness = next.ObjectWitness
		}
	case "source-stop-requested":
		expected.Phase, expected.Exited = "source-stopped", next.Exited
	case "source-stopped":
		expected.Phase = "copy-requested"
	case "copy-requested":
		if !r.Restore.Requested && r.CopyRetryRun != r.AttemptRun && next.CopyRetryRun == r.AttemptRun && next.Copy == (benchmarkResource{}) {
			expected.CopyRetryRun = r.AttemptRun
			expected.Copy = benchmarkResource{}
			return expected == next
		}
		if r.Copy == (benchmarkResource{}) {
			expected.Copy = next.Copy
		} else {
			expected.Phase, expected.Digest = "copy-verified", next.Digest
		}
	case "copy-verified":
		expected.Phase = "activation-requested"
	case "activation-requested":
		switch {
		case r.ActivationReplicaSet == (benchmarkResource{}):
			expected.ActivationReplicaSet = next.ActivationReplicaSet
		case r.ActivationFence.BindingUID == "":
			if !extendRustFSCopyFence(r.ActivationFence, next.ActivationFence) {
				return false
			}
			expected.ActivationFence = next.ActivationFence
		default:
			expected.Phase = "v2-start-requested"
		}
	case "v2-start-requested":
		expected.Phase, expected.ServingPod = "v2-verified", next.ServingPod
		expected.ServingContainer, expected.V2ObjectWitness = next.ServingContainer, next.V2ObjectWitness
	case "v2-verified":
		if r.RetainedClaimFence.BindingUID == "" {
			if !extendRustFSCopyFence(r.RetainedClaimFence, next.RetainedClaimFence) {
				return false
			}
			expected.RetainedClaimFence = next.RetainedClaimFence
		} else if next.Phase == r.Phase {
			expected.ServingPod = next.ServingPod
			expected.ServingContainer, expected.V2ObjectWitness = next.ServingContainer, next.V2ObjectWitness
		} else {
			expected.Phase = "serving-v2"
		}
	}
	return expected == next
}

func extendRustFSCopyFence(prior, next benchmarkFenceReceipt) bool {
	if prior.PolicyUID == "" {
		return next.PolicyUID != "" && next.BindingUID == ""
	}
	return prior.PolicyUID == next.PolicyUID && prior.BindingUID == "" && next.BindingUID != ""
}

func (c client) advanceRustFSCopy(ctx context.Context, cm object, prior, next rustFSCopyRecord) error {
	observed, err := readRustFSCopyRecord(cm)
	if c.context != "admin@prod" || err != nil || observed != prior || !prior.accepts(next) ||
		sourceCurrent(ctx, c.run, next.AttemptSource) != nil {
		return errRustFSCopy
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := c.patch(ctx, "configmap", "longhorn-system", cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)}); err != nil {
		return err
	}
	fresh, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	actual, decodeErr := readRustFSCopyRecord(fresh)
	if err != nil || decodeErr != nil || benchmarkIdentity(fresh) != benchmarkIdentity(cm) || actual != next {
		return errRustFSCopy
	}
	return nil
}

func (c client) beginRustFSCopy(ctx context.Context, prep rustFSCopyPreflight, run, source string) (rustFSCopyRecord, error) {
	var zero rustFSCopyRecord
	existing, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, true)
	if err != nil || c.context != "admin@prod" {
		return zero, errRustFSCopy
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil {
		return zero, err
	}
	if _, err := rustFSReleasePauseChanges(release, prep.Original.Release, run, source); err != nil {
		return zero, err
	}
	releaseSpec, err := rustFSReleaseSpecDigest(release)
	if err != nil {
		return zero, err
	}
	current, err := readRustFSSource(ctx, c)
	if err != nil || current != prep.Original {
		return zero, errRustFSCopy
	}
	if existing != nil {
		if err := c.archiveRustFSRolledBackCopy(ctx, existing, prep, source); err != nil {
			return zero, err
		}
	}
	reused, err := c.rustFSStageMayContainIncompleteCopy(ctx, prep)
	if err != nil {
		return zero, err
	}
	initial := rustFSCopyRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		StageID: prep.StageID, Service: prep.Service, Stage: prep.Stage, Original: prep.Original, ObjectWitness: prep.ObjectWitness, ReleaseSpec: releaseSpec,
		Backup: prep.Backup, ReusedStage: reused, Phase: "qualified",
		ExplicitHelmSuspend: value(release, "spec", "suspend") != nil}
	if !initial.valid() {
		return zero, errRustFSCopy
	}
	raw, err := json.Marshal(initial)
	if err != nil {
		return zero, err
	}
	desired := object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": rustFSCopyJournalName, "namespace": "longhorn-system",
			"annotations": object{rustFSCopyOwner: run + ":" + source}},
		"data": object{"record": string(raw)},
	}
	created, err := c.create(ctx, source, desired)
	if err != nil {
		return zero, err
	}
	observed, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	receipt, decodeErr := readRustFSCopyRecord(observed)
	if err != nil || decodeErr != nil || benchmarkIdentity(observed) != benchmarkIdentity(created) || receipt != initial {
		return zero, errRustFSCopy
	}
	return receipt, nil
}
