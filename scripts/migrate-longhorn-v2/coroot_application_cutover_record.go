package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"
)

var errCorootApplicationCutover = errors.New("the Coroot application cutover journal is unverified")

type corootApplicationCutoverRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	Phase, Creating, Executor, Rollback    string
	Stage                                  corootApplicationStageRecord
	Backup                                 corootApplicationBackup
	Owner, Peer                            benchmarkResource
	Process                                corootClickHouseProcess
	PodFence, ClaimFence                   benchmarkFenceReceipt
	StopRequestedAt                        string
	CopyPod, CopyPolicy, CopyGate          benchmarkResource
	Isolation                              corootClickHouseIsolationReceipt
	Checksum                               string
	Replacement, Serving, Restored         benchmarkResource
}

var corootApplicationCutoverPhases = [...]string{
	"planned", "pod-policy-created", "pod-binding-created", "claim-policy-created", "claim-binding-created",
	"fences-ready", "eviction-requested", "original-stopped",
	"copy-policy-created", "copy-gate-created", "copy-pod-created", "copy-permitted", "copy-verified",
	"copy-retired", "release-requested", "storage-released",
	"replacement-requested", "replacement-created", "destination-bound", "activation-requested",
	"activation-released", "replacement-verified", "serving-v2",
}

func (r corootApplicationCutoverRecord) name() string {
	return "longhorn-v2-coroot-app-cutover-" + strconv.Itoa(r.Stage.Ordinal)
}

func (r corootApplicationCutoverRecord) valid() bool {
	phase := slices.Index(corootApplicationCutoverPhases[:], r.Phase)
	if _, err := corootApplicationCopySource(r.Stage, r.Run, r.Source); err != nil || phase < 0 ||
		!validBenchmarkOwner(r.AttemptRun, r.AttemptSource) || r.AttemptRun == r.Stage.Run || r.AttemptRun == r.Stage.AttemptRun ||
		r.AttemptRun == r.Run && r.AttemptSource != r.Source || !validCorootClickHouseFenceUser(r.Executor) ||
		!stageResourceMatches(r.Owner, "coroot", corootApplicationNamespace) ||
		!stageResourceMatches(r.Peer, corootApplication+"-"+strconv.Itoa(1-r.Stage.Ordinal), corootApplicationNamespace) {
		return false
	}
	if r.Creating != "" && (!isCorootApplicationCutoverAsset(r.Creating) || phase+1 == len(corootApplicationCutoverPhases) ||
		corootApplicationCutoverPhases[phase+1] != r.Creating) {
		return false
	}
	reached := func(name string) bool { return phase >= slices.Index(corootApplicationCutoverPhases[:], name) }
	if r.Rollback != "" && (r.Creating != "" || reached("release-requested") ||
		(r.Rollback != "requested" && r.Rollback != "pod-fence-released" && r.Rollback != "original-serving")) {
		return false
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	started, err := time.Parse(time.RFC3339Nano, r.Process.StartedAt)
	if err != nil || !postgresContainerID.MatchString(r.Process.Container) || !r.Backup.matches(member) ||
		!stageResourceMatches(member.Pod, corootApplication+"-"+strconv.Itoa(r.Stage.Ordinal), corootApplicationNamespace) ||
		member.Pod.UID == r.Peer.UID {
		return false
	}
	seen := map[string]bool{
		member.Pod.UID: true, r.Peer.UID: true, r.Owner.UID: true, member.Source.ClaimUID: true, member.Source.PVUID: true,
		r.Stage.Claim.UID: true, r.Stage.PV.UID: true, r.Stage.Volume.UID: true,
	}
	if len(seen) != 8 || seen[""] {
		return false
	}
	for _, fence := range []struct{ phase, uid string }{
		{"pod-policy-created", r.PodFence.PolicyUID}, {"pod-binding-created", r.PodFence.BindingUID},
		{"claim-policy-created", r.ClaimFence.PolicyUID}, {"claim-binding-created", r.ClaimFence.BindingUID},
	} {
		if reached(fence.phase) {
			if seen[fence.uid] || !isolationUID.MatchString(fence.uid) {
				return false
			}
			seen[fence.uid] = true
		} else if fence.uid != "" {
			return false
		}
	}
	if reached("eviction-requested") {
		stop, err := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
		if err != nil || !stop.After(started) || r.StopRequestedAt != stop.UTC().Format(time.RFC3339Nano) {
			return false
		}
	} else if r.StopRequestedAt != "" {
		return false
	}
	for _, receipt := range []struct {
		phase string
		name  string
		id    benchmarkResource
	}{
		{"copy-pod-created", corootApplicationCopyPodPrefix + r.Run, r.CopyPod},
		{"copy-policy-created", corootApplicationCopyIsolation.Prefix + r.Run, r.CopyPolicy},
		{"copy-gate-created", corootApplicationCopyGatePrefix + r.Run, r.CopyGate},
		{"replacement-created", member.Source.Claim, r.Replacement},
		{"replacement-verified", member.Pod.Name, r.Serving},
	} {
		if reached(receipt.phase) {
			if seen[receipt.id.UID] || !stageResourceMatches(receipt.id, receipt.name, corootApplicationNamespace) {
				return false
			}
			seen[receipt.id.UID] = true
		} else if receipt.id != (benchmarkResource{}) {
			return false
		}
	}
	if r.Rollback == "original-serving" {
		if !stageResourceMatches(r.Restored, member.Pod.Name, corootApplicationNamespace) ||
			(r.Restored != member.Pod && seen[r.Restored.UID]) {
			return false
		}
	} else if r.Restored != (benchmarkResource{}) {
		return false
	}
	return (reached("copy-permitted") && r.Isolation.valid() || !reached("copy-permitted") && r.Isolation == (corootClickHouseIsolationReceipt{})) &&
		(reached("copy-verified") && retentionDigest.MatchString(r.Checksum) || !reached("copy-verified") && r.Checksum == "")
}

func (r corootApplicationCutoverRecord) canAdvance(next corootApplicationCutoverRecord) bool {
	phase := slices.Index(corootApplicationCutoverPhases[:], r.Phase)
	if !r.valid() || !next.valid() || r.Rollback != "" || next.Rollback != "" || phase+1 == len(corootApplicationCutoverPhases) {
		return false
	}
	if r.Creating == "" && next.Creating != "" {
		r.Creating = next.Creating
		return r == next
	}
	if next.Creating != "" || next.Phase != corootApplicationCutoverPhases[phase+1] ||
		isCorootApplicationCutoverAsset(next.Phase) != (r.Creating == next.Phase) {
		return false
	}
	switch next.Phase {
	case "pod-policy-created":
		r.PodFence.PolicyUID = next.PodFence.PolicyUID
	case "pod-binding-created":
		r.PodFence.BindingUID = next.PodFence.BindingUID
	case "claim-policy-created":
		r.ClaimFence.PolicyUID = next.ClaimFence.PolicyUID
	case "claim-binding-created":
		r.ClaimFence.BindingUID = next.ClaimFence.BindingUID
	case "eviction-requested":
		r.StopRequestedAt = next.StopRequestedAt
	case "copy-policy-created":
		r.CopyPolicy = next.CopyPolicy
	case "copy-gate-created":
		r.CopyGate = next.CopyGate
	case "copy-pod-created":
		r.CopyPod = next.CopyPod
	case "copy-permitted":
		r.Isolation = next.Isolation
	case "copy-verified":
		r.Checksum = next.Checksum
	case "replacement-created":
		r.Replacement = next.Replacement
	case "replacement-verified":
		r.Serving = next.Serving
	}
	r.Phase, r.Creating = next.Phase, ""
	return r == next
}

func (r corootApplicationCutoverRecord) canRollback(next corootApplicationCutoverRecord) bool {
	if !r.valid() || !next.valid() {
		return false
	}
	switch r.Rollback {
	case "":
		r.Rollback = "requested"
	case "requested":
		r.Rollback = "pod-fence-released"
	case "pod-fence-released":
		r.Rollback, r.Restored = "original-serving", next.Restored
	default:
		return false
	}
	return r == next
}

func readCorootApplicationCutoverRecord(cm object, ordinal int) (corootApplicationCutoverRecord, error) {
	var record corootApplicationCutoverRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || len(raw) > 24<<10 ||
		len(valueObject(cm, "data")) != 1 || value(cm, "metadata", "ownerReferences") != nil ||
		json.Unmarshal([]byte(raw), &record) != nil || !record.valid() || record.Stage.Ordinal != ordinal ||
		text(cm, "metadata", "name") != record.name() ||
		text(cm, "metadata", "annotations", corootApplicationCopyOwner) != record.Run+":"+record.Source {
		return record, errCorootApplicationCutover
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return record, errCorootApplicationCutover
	}
	return record, nil
}
