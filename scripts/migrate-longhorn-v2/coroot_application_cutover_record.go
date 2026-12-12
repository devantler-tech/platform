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
	Phase, Executor                        string
	Stage                                  corootApplicationStageRecord
	Owner, Peer                            benchmarkResource
	Process                                corootClickHouseProcess
	PodFence, ClaimFence                   benchmarkFenceReceipt
	StopRequestedAt                        string
	CopyPod, CopyPolicy, CopyGate          benchmarkResource
	Isolation                              corootClickHouseIsolationReceipt
	Checksum                               string
	Replacement, Serving                   benchmarkResource
}

var corootApplicationCutoverPhases = [...]string{
	"planned", "fences-ready", "eviction-requested", "original-stopped",
	"copy-pod-created", "copy-permitted", "copy-verified", "storage-released",
	"replacement-created", "destination-bound", "serving-v2",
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
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	started, err := time.Parse(time.RFC3339Nano, r.Process.StartedAt)
	if err != nil || !postgresContainerID.MatchString(r.Process.Container) ||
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
	for _, uid := range []string{r.PodFence.PolicyUID, r.PodFence.BindingUID, r.ClaimFence.PolicyUID, r.ClaimFence.BindingUID} {
		if phase >= 1 {
			if seen[uid] || !isolationUID.MatchString(uid) {
				return false
			}
			seen[uid] = true
		} else if uid != "" {
			return false
		}
	}
	if phase >= 2 {
		stop, err := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
		if err != nil || !stop.After(started) || r.StopRequestedAt != stop.UTC().Format(time.RFC3339Nano) {
			return false
		}
	} else if r.StopRequestedAt != "" {
		return false
	}
	for _, receipt := range []struct {
		phase int
		name  string
		id    benchmarkResource
	}{
		{4, corootApplicationCopyPodPrefix + r.Run, r.CopyPod},
		{4, corootApplicationCopyIsolation.Prefix + r.Run, r.CopyPolicy},
		{4, corootApplicationCopyGatePrefix + r.Run, r.CopyGate},
		{8, member.Source.Claim, r.Replacement},
		{10, member.Pod.Name, r.Serving},
	} {
		if phase >= receipt.phase {
			if seen[receipt.id.UID] || !stageResourceMatches(receipt.id, receipt.name, corootApplicationNamespace) {
				return false
			}
			seen[receipt.id.UID] = true
		} else if receipt.id != (benchmarkResource{}) {
			return false
		}
	}
	return (phase >= 5 && r.Isolation.valid() || phase < 5 && r.Isolation == (corootClickHouseIsolationReceipt{})) &&
		(phase >= 6 && retentionDigest.MatchString(r.Checksum) || phase < 6 && r.Checksum == "")
}

func (r corootApplicationCutoverRecord) canAdvance(next corootApplicationCutoverRecord) bool {
	phase := slices.Index(corootApplicationCutoverPhases[:], r.Phase)
	if !r.valid() || !next.valid() || phase+1 == len(corootApplicationCutoverPhases) ||
		next.Phase != corootApplicationCutoverPhases[phase+1] {
		return false
	}
	switch next.Phase {
	case "fences-ready":
		r.PodFence, r.ClaimFence = next.PodFence, next.ClaimFence
	case "eviction-requested":
		r.StopRequestedAt = next.StopRequestedAt
	case "copy-pod-created":
		r.CopyPod, r.CopyPolicy, r.CopyGate = next.CopyPod, next.CopyPolicy, next.CopyGate
	case "copy-permitted":
		r.Isolation = next.Isolation
	case "copy-verified":
		r.Checksum = next.Checksum
	case "replacement-created":
		r.Replacement = next.Replacement
	case "serving-v2":
		r.Serving = next.Serving
	}
	r.Phase = next.Phase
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
