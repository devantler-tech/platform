package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"
)

var errCorootClickHouseCutover = errors.New("the ClickHouse member cutover record is unverified")

type corootClickHouseCutoverRecord struct {
	Run, Source, Phase, FenceUser    string
	AttemptRun, AttemptSource        string
	AttemptDispatchSource            string `json:",omitempty"`
	Rollback                         string `json:",omitempty"`
	Creating                         string `json:",omitempty"`
	Stage                            corootClickHouseStageRecord
	Rebind                           corootClickHouseRebind
	PodFence, ClaimFence             benchmarkFenceReceipt
	StopRequestedAt                  string `json:",omitempty"`
	CopyPod, CopyGate, CopyIsolation benchmarkResource
	Isolation                        corootClickHouseIsolationReceipt
	Replacement, Serving             benchmarkResource
	RecoveredPeer                    corootClickHouseSource `json:",omitzero"`
}

func newCorootClickHouseCutoverRecord(run, source, fenceUser string, stage corootClickHouseStageRecord, controller benchmarkResource) (corootClickHouseCutoverRecord, error) {
	if !validBenchmarkOwner(run, source) || !stage.validate() || stage.Phase != "staged-detached" ||
		run == stage.Run || run == stage.AttemptRun || !validCorootClickHouseFenceUser(fenceUser) ||
		!stageResourceMatches(controller, "coroot", corootClickHouseNamespace) {
		return corootClickHouseCutoverRecord{}, errCorootClickHouseCutover
	}
	member := stage.Before.Members[stage.Ordinal]
	return corootClickHouseCutoverRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source, Phase: "planned", FenceUser: fenceUser, Stage: stage,
		Rebind: corootClickHouseRebind{
			Run: run, Source: source, StageRun: stage.Run, Coroot: controller, ProviderID: member.Volume.Handle,
			OriginalClaim: benchmarkResource{Name: member.Volume.Claim, Namespace: member.Volume.Namespace, UID: member.Volume.ClaimUID},
			OriginalPV:    benchmarkResource{Name: member.Volume.PV, UID: member.Volume.PVUID},
			StagedClaim:   stage.Claim, DestinationPV: stage.PV, Destination: stage.Volume,
		},
	}, nil
}

var corootClickHouseCutoverPhases = []string{
	"planned", "pod-policy-created", "pod-binding-created", "claim-policy-created", "claim-binding-created",
	"fences-verified", "eviction-requested", "clean-shutdown",
	"copy-isolation-created", "copy-gate-created", "copy-pod-created", "copy-permitted", "copy-verified",
	"copied-volumes-detached", "claim-release-requested",
	"claims-released", "replacement-create-requested", "replacement-created", "destination-rebind-requested", "destination-bound",
	"member-release-requested", "member-released", "replacement-verified", "complete",
}

func (r corootClickHouseCutoverRecord) validate() bool {
	initial, err := newCorootClickHouseCutoverRecord(r.Run, r.Source, r.FenceUser, r.Stage, r.Rebind.Coroot)
	phase := slices.Index(corootClickHouseCutoverPhases, r.Phase)
	if err != nil || phase < 0 || r.Rebind != initial.Rebind || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		(r.AttemptRun == r.Run && r.AttemptSource != r.Source) ||
		r.AttemptRun == r.Stage.Run || r.AttemptRun == r.Stage.AttemptRun {
		return false
	}
	if r.AttemptDispatchSource != "" && (r.AttemptRun == r.Run || r.AttemptDispatchSource == r.AttemptSource ||
		!validBenchmarkOwner(r.AttemptRun, r.AttemptDispatchSource)) {
		return false
	}
	if r.RecoveredPeer != (corootClickHouseSource{}) &&
		(r.AttemptRun == r.Run || !r.matchesStagedPeerStorage(r.RecoveredPeer)) {
		return false
	}
	if r.Rollback != "" && (!r.canReopenOriginal() || (r.Rollback != "requested" && r.Rollback != "source-ready")) {
		return false
	}
	if r.Creating != "" && (phase+1 == len(corootClickHouseCutoverPhases) ||
		r.Creating != corootClickHouseCutoverPhases[phase+1] || !isCorootClickHouseAssetPhase(r.Creating)) {
		return false
	}
	seen := map[string]bool{}
	for _, step := range []struct{ phase, uid string }{
		{"pod-policy-created", r.PodFence.PolicyUID}, {"pod-binding-created", r.PodFence.BindingUID},
		{"claim-policy-created", r.ClaimFence.PolicyUID}, {"claim-binding-created", r.ClaimFence.BindingUID},
	} {
		if phase >= slices.Index(corootClickHouseCutoverPhases, step.phase) {
			if !isolationUID.MatchString(step.uid) || seen[step.uid] {
				return false
			}
			seen[step.uid] = true
		} else if step.uid != "" {
			return false
		}
	}
	if phase >= slices.Index(corootClickHouseCutoverPhases, "eviction-requested") {
		stamp, err := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
		started, _ := time.Parse(time.RFC3339Nano, r.Stage.Before.Members[r.Stage.Ordinal].Process.StartedAt)
		if err != nil || r.StopRequestedAt != stamp.UTC().Format(time.RFC3339Nano) || !stamp.After(started) {
			return false
		}
	} else if r.StopRequestedAt != "" {
		return false
	}
	for _, step := range []struct {
		phase, name string
		resource    benchmarkResource
	}{
		{"copy-isolation-created", corootClickHouseCopyIsolation.Prefix + r.Run, r.CopyIsolation},
		{"copy-gate-created", corootClickHouseCopyPrefix + "gate-" + r.Run, r.CopyGate},
		{"copy-pod-created", corootClickHouseCopyPrefix + r.Run, r.CopyPod},
	} {
		if phase >= slices.Index(corootClickHouseCutoverPhases, step.phase) {
			if !stageResourceMatches(step.resource, step.name, corootClickHouseNamespace) || seen[step.resource.UID] {
				return false
			}
			seen[step.resource.UID] = true
		} else if step.resource != (benchmarkResource{}) {
			return false
		}
	}
	if phase >= slices.Index(corootClickHouseCutoverPhases, "copy-permitted") {
		if !r.Isolation.valid() {
			return false
		}
	} else if r.Isolation != (corootClickHouseIsolationReceipt{}) {
		return false
	}
	if phase < slices.Index(corootClickHouseCutoverPhases, "replacement-created") {
		return r.Replacement == (benchmarkResource{}) && r.Serving == (benchmarkResource{})
	}
	if !stageResourceMatches(r.Replacement, initial.Rebind.OriginalClaim.Name, corootClickHouseNamespace) ||
		r.Replacement.UID == initial.Rebind.OriginalClaim.UID || r.Replacement.UID == r.Stage.Claim.UID {
		return false
	}
	if phase < slices.Index(corootClickHouseCutoverPhases, "replacement-verified") {
		return r.Serving == (benchmarkResource{})
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal].Pod
	return stageResourceMatches(r.Serving, member.Name, corootClickHouseNamespace) && r.Serving.UID != member.UID
}

func (r corootClickHouseCutoverRecord) servingPeer() corootClickHouseSource {
	if r.RecoveredPeer != (corootClickHouseSource{}) {
		return r.RecoveredPeer
	}
	return r.Stage.Before.Members[1-r.Stage.Ordinal]
}

func (r corootClickHouseCutoverRecord) matchesStagedPeerStorage(peer corootClickHouseSource) bool {
	staged := r.Stage.Before.Members[1-r.Stage.Ordinal]
	started, err := time.Parse(time.RFC3339Nano, peer.Process.StartedAt)
	return stageResourceMatches(peer.Pod, staged.Pod.Name, corootClickHouseNamespace) &&
		kubeNamespace.MatchString(peer.Node) && peer.Node != r.Stage.Before.Members[r.Stage.Ordinal].Node &&
		postgresContainerID.MatchString(peer.Process.Container) && err == nil && !started.IsZero() &&
		providerRetentionDigest(peer.Volume) == providerRetentionDigest(staged.Volume)
}

func (r corootClickHouseCutoverRecord) attemptWorkflowSource() string {
	if r.AttemptDispatchSource != "" {
		return r.AttemptDispatchSource
	}
	return r.AttemptSource
}

func (r corootClickHouseCutoverRecord) withRecoveredPeer(peer corootClickHouseSource) (corootClickHouseCutoverRecord, error) {
	if r.AttemptRun == r.Run || r.Phase == "complete" || r.Rollback != "" || !r.matchesStagedPeerStorage(peer) {
		return r, errCorootClickHouseCutover
	}
	r.RecoveredPeer = peer
	return r, nil
}

func (r corootClickHouseCutoverRecord) withRecoveredReplacementPod(pod benchmarkResource) (corootClickHouseCutoverRecord, error) {
	original := r.Stage.Before.Members[r.Stage.Ordinal].Pod
	if r.AttemptRun == r.Run || r.Phase != "replacement-verified" || r.Rollback != "" ||
		!stageResourceMatches(pod, original.Name, corootClickHouseNamespace) || pod.UID == original.UID {
		return r, errCorootClickHouseCutover
	}
	r.Serving = pod
	return r, nil
}

// Later phases may have served writes from V2. They cannot safely reopen the
// old source, which contains only the data from before the cutover.
func (r corootClickHouseCutoverRecord) canReopenOriginal() bool {
	index := slices.Index(corootClickHouseCutoverPhases, r.Phase)
	return index >= 0 && index < slices.Index(corootClickHouseCutoverPhases, "claims-released")
}

func validCorootClickHouseCutoverProgress(current, next corootClickHouseCutoverRecord) bool {
	if !current.validate() || !next.validate() || current.Rollback != "" || next.Rollback != "" {
		return false
	}
	if next.Phase == current.Phase {
		if current.Creating != "" || next.Creating == "" {
			return false
		}
		current.Creating = next.Creating
		return current == next
	}
	index := slices.Index(corootClickHouseCutoverPhases, current.Phase)
	if index < 0 || index+1 == len(corootClickHouseCutoverPhases) ||
		next.Phase != corootClickHouseCutoverPhases[index+1] || next.Creating != "" {
		return false
	}
	if isCorootClickHouseAssetPhase(next.Phase) && current.Creating != next.Phase {
		return false
	}
	current.Phase, current.Creating = next.Phase, ""
	switch next.Phase {
	case "pod-policy-created":
		current.PodFence.PolicyUID = next.PodFence.PolicyUID
	case "pod-binding-created":
		current.PodFence.BindingUID = next.PodFence.BindingUID
	case "claim-policy-created":
		current.ClaimFence.PolicyUID = next.ClaimFence.PolicyUID
	case "claim-binding-created":
		current.ClaimFence.BindingUID = next.ClaimFence.BindingUID
	case "eviction-requested":
		current.StopRequestedAt = next.StopRequestedAt
	case "copy-isolation-created":
		current.CopyIsolation = next.CopyIsolation
	case "copy-gate-created":
		current.CopyGate = next.CopyGate
	case "copy-pod-created":
		current.CopyPod = next.CopyPod
	case "copy-permitted":
		current.Isolation = next.Isolation
	case "replacement-created":
		current.Replacement = next.Replacement
	case "replacement-verified":
		current.Serving = next.Serving
	}
	return current == next
}

func (r corootClickHouseCutoverRecord) journalName() string {
	return "longhorn-v2-coroot-clickhouse-cutover-" + strconv.Itoa(r.Stage.Ordinal)
}

func readCorootClickHouseCutoverRecord(cm object) (corootClickHouseCutoverRecord, error) {
	var record corootClickHouseCutoverRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 24<<10 || json.Unmarshal([]byte(raw), &record) != nil || !record.validate() ||
		text(cm, "metadata", "name") != record.journalName() ||
		text(cm, "metadata", "annotations", corootClickHouseCopyOwner) != record.Run+":"+record.Source {
		return record, errCorootClickHouseCutover
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return record, errCorootClickHouseCutover
	}
	return record, nil
}

type corootClickHouseCutoverJournal struct {
	client   client
	identity benchmarkResource
	record   corootClickHouseCutoverRecord
}

func beginCorootClickHouseCutover(ctx context.Context, c client, record corootClickHouseCutoverRecord) (corootClickHouseCutoverJournal, error) {
	var none corootClickHouseCutoverJournal
	if c.context != "admin@prod" || record.Phase != "planned" || record.Creating != "" ||
		record.AttemptRun != record.Run || record.AttemptSource != record.Source || !record.validate() {
		return none, errCorootClickHouseCutover
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return none, err
	}
	name := record.journalName()
	created, err := c.create(ctx, record.Source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": name, "namespace": "longhorn-system",
			"annotations": object{corootClickHouseCopyOwner: record.Run + ":" + record.Source},
		},
		"data": object{"record": string(encoded)},
	})
	if err != nil {
		return none, err
	}
	current, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(created) {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	observed, err := readCorootClickHouseCutoverRecord(current)
	if err != nil || observed != record {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	return corootClickHouseCutoverJournal{client: c, identity: benchmarkIdentity(current), record: record}, nil
}

func (j *corootClickHouseCutoverJournal) advance(ctx context.Context, next corootClickHouseCutoverRecord) error {
	if j.client.context != "admin@prod" || !validCorootClickHouseCutoverProgress(j.record, next) {
		return errCorootClickHouseCutover
	}
	return j.write(ctx, next)
}

func (j *corootClickHouseCutoverJournal) write(ctx context.Context, next corootClickHouseCutoverRecord) error {
	if j.client.context != "admin@prod" || !next.validate() {
		return errCorootClickHouseCutover
	}
	current, err := j.client.get(ctx, "configmap", "longhorn-system", j.identity.Name, false)
	if err != nil || benchmarkIdentity(current) != j.identity {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	observed, err := readCorootClickHouseCutoverRecord(current)
	if err != nil || observed != j.record {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.client.run, next.AttemptSource); err != nil {
		return err
	}
	if err := j.client.patch(ctx, "configmap", "longhorn-system", current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(encoded)}); err != nil {
		return err
	}
	updated, err := j.client.get(ctx, "configmap", "longhorn-system", j.identity.Name, false)
	if err != nil || benchmarkIdentity(updated) != j.identity {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	observed, err = readCorootClickHouseCutoverRecord(updated)
	if err != nil || observed != next {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	j.record = next
	return nil
}
